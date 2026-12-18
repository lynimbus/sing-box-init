package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// giffgaff VoWiFi（高通 r_rmnet_data*，UDP 500/4500）修复。
//
// sing-box 的 auto_redirect 已经装好 tun0 / table 2022 的 mark 规则，这里补的是
// 基带反向网卡 r_rmnet_data* 特有的部分：
//   - 卸载 rmnet_wlan.ko（失败时退回 generic netlink RESET），解除 rx_handler 旁路；
//   - sysctl：ip_forward、tun0/r_rmnet_data* forwarding、accept_local、rp_filter；
//   - mangle PREROUTING：给 r_rmnet_data+ 的 UDP 500/4500 打 input mark，
//     让它们命中 auto_redirect 的 `fwmark 0x400000/0x600000 lookup 2022` 进 tun0；
//   - raw PREROUTING DROP + AF_PACKET 回包注入（vowifi_reply.go）；
//   - 关闭高通 IPA 硬件卸载（stop ipacm + tether_offload_disabled=1）；
//   - KEEP 模式下根据当前 XFRM SA 发送周期 NAT-T 保活，避免代理 UDP NAT 空闲超时。
//
// KEEP 模式（默认，SING_BOX_VOWIFI_KEEP=0 可退回旧模式）与厂商 rmnet_wlan
// 共存：用 genl SET_DEV 把 WLAN 转发目标切到 tun0，IKE 上下行都由
// rmnet_wlan 转发，下行 ESP-in-UDP 交给内核 XFRM 解密；此时不装 raw DROP、
// 不跑 AF_PACKET 注入（否则 IKE/ESP 会重复投递，XFRM 也收不到下行 ESP）。
//
// 这些接口（tun0 / r_rmnet_data*）会在 Wi-Fi Calling PDN 建立后才出现，厂商也可能
// 重置 sysctl、iptables 或重新加载 rmnet_wlan，所以全部幂等并周期重放。

const (
	vowifiInterval     = time.Second
	vowifiResetEvery   = 2 * time.Second
	vowifiOffloadEvery = 30 * time.Second
	vowifiChain        = "SINGBOX_VOWIFI"
	vowifiRawChain     = "SINGBOX_VOWIFI_RAW"
	vowifiMark         = "0x400000/0x600000"
	vowifiTable        = "2022"
	vowifiRulePriority = "9001"
	vowifiCmdTimeout   = 3 * time.Second
)

type vowifiFixer struct {
	lastApply     time.Time
	lastRmnet     time.Time
	lastOffload   time.Time
	lastKeepalive time.Time
	lastWarn      string
	keepaliveDesc string
	rmnetOff      bool
	offloadOK     bool
	rulesSynced   bool
	replyStarted  bool
	tunHooked     bool
	keepMode      bool
}

// vowifiEnabled 默认只在 Android root 下启用；本地 test_local.sh 没有 /system/bin/iptables，
// 不会误改宿主机的网络配置。可用 SING_BOX_VOWIFI=0/1 显式覆盖。
func vowifiEnabled() bool {
	if v := os.Getenv("SING_BOX_VOWIFI"); v != "" {
		return v != "0" && v != "false"
	}
	return fileExists("/system/bin/iptables") && os.Geteuid() == 0
}

// vowifiKeepMode 默认启用 KEEP 模式（保留 rmnet_wlan，实机 giffgaff VoWiFi
// 注册成功）；SING_BOX_VOWIFI_KEEP=0/false 时退回卸载 rmnet_wlan 的旧路径。
func vowifiKeepMode() bool {
	if v := os.Getenv("SING_BOX_VOWIFI_KEEP"); v != "" {
		return v != "0" && v != "false"
	}
	return true
}

func (f *vowifiFixer) apply(a *app) {
	if !vowifiEnabled() {
		return
	}
	now := time.Now()
	if !f.lastApply.IsZero() && now.Sub(f.lastApply) < vowifiInterval {
		return
	}
	f.lastApply = now

	keep := vowifiKeepMode()
	if keep != f.keepMode {
		f.keepMode = keep
		f.rulesSynced = false
		f.replyStarted = false
		f.lastKeepalive = time.Time{}
		f.keepaliveDesc = ""
		if keep {
			a.log("INFO", "VoWiFi: KEEP 模式：保留 rmnet_wlan，IKE/ESP 数据面经 sing-box 代理")
		}
	}
	if keep {
		f.ensureRmnetTun(a, now)
	} else {
		f.ensureRmnetOff(a, now)
	}
	applyVowifiSysctls(a, f)
	if !f.rulesSynced {
		synced := false
		if keep {
			synced = syncVowifiChainsKeep(a, f)
		} else {
			synced = syncVowifiChains(a, f)
		}
		f.rulesSynced = synced
	} else {
		ensureVowifiMark(a, f)
		if keep {
			ensureVowifiRawDropRemoved(a, f)
		} else {
			ensureVowifiRawDrop(a, f)
		}
	}
	ensureVowifiRoute(a, f)
	if f.lastOffload.IsZero() || now.Sub(f.lastOffload) >= vowifiOffloadEvery {
		if os.Getenv("SING_BOX_VOWIFI_NOIPA") == "1" {
			f.offloadOK = true
		} else {
			ok := disableIPAOffload(a, f)
			if ok && !f.offloadOK {
				a.log("INFO", "VoWiFi: 已关闭高通 IPA 硬件卸载 (ipacm / tether_offload_disabled=1)")
			}
			f.offloadOK = ok
		}
		f.lastOffload = now
	}
	if f.keepMode {
		f.ensureVowifiKeepalive(a, now)
		// KEEP 模式下回包由 rmnet_wlan 的 rx_handler 转回基带（IKE），ESP 则交给
		// 内核 XFRM 解密；AF_PACKET 注入只会造成 IKE/ESP 重复投递，不启动。
		return
	}
	if !f.replyStarted {
		f.replyStarted = true
		go runVowifiReply(a)
	}
}

// ensureRmnetTun 保留 rmnet_wlan.ko，只把其 WLAN 转发目标从 wlan0 改为 tun0，
// 并给基带出口段在 main 表补一条 dev tun0 路由，供 rmnet_wlan 的 oif=tun0
// 路由查找命中。这样上行报文进 sing-box，回包写入 tun0 后由 rmnet_wlan 的
// rx_handler 按 fwd_info/tuple 转回基带，同时厂商后续 genl 调用仍然成功。
func (f *vowifiFixer) ensureRmnetTun(a *app, now time.Time) {
	if !f.lastRmnet.IsZero() && now.Sub(f.lastRmnet) < vowifiResetEvery {
		return
	}
	f.lastRmnet = now
	if !dirExists("/sys/module/rmnet_wlan") || !dirExists("/sys/class/net/tun0") {
		return
	}
	if err := setRmnetWlanDev("tun0", rmnetWlanNetWlan); err != nil {
		f.warn(a, "rmnet_wlan SET_DEV tun0 失败: %v", err)
		return
	}
	ip := systemBin("ip")
	if out, err := runWithTimeout(vowifiCmdTimeout, "", ip, "route", "add", "87.194.0.0/16", "dev", "tun0"); err != nil &&
		!strings.Contains(string(out), "File exists") {
		f.warn(a, "ePDG 路由 dev tun0 添加失败: %v %s", err, strings.TrimSpace(string(out)))
	}
	if !f.tunHooked {
		f.tunHooked = true
		a.log("INFO", "VoWiFi: rmnet_wlan WLAN 设备已切到 tun0，ePDG 路由经 tun0")
	}
}

// ensureRmnetOff 卸载 rmnet_wlan.ko。实测有两个关键点：
//  1. 开机阶段不能立刻卸载：vendor IMS 需要通过 rmnet_wlan genl 配置 WLAN 代理，
//     模块不在时 IMS PDP 直接失败，r_rmnet_data* 不会启用；
//  2. 等任意 r_rmnet_data* 接口 UP（IMS PDN 已建立）后再 rmmod，撤掉 hook；
//     只做 generic netlink RESET 不够，hook 仍会消费报文并在 fwd_info 为空时丢弃。
func (f *vowifiFixer) ensureRmnetOff(a *app, now time.Time) {
	if !f.lastRmnet.IsZero() && now.Sub(f.lastRmnet) < vowifiResetEvery {
		return
	}
	f.lastRmnet = now
	if !dirExists("/sys/module/rmnet_wlan") {
		f.rmnetOff = true
		return
	}
	if !hasUpRmnetReverse() {
		return
	}
	if err := unloadRmnetWlan(); err == nil {
		if !f.rmnetOff {
			a.log("INFO", "VoWiFi: 已卸载 rmnet_wlan（解除 r_rmnet_data* rx_handler 旁路）")
		}
		f.rmnetOff = true
		return
	} else if err2 := resetRmnetWlan(); err2 != nil {
		f.rmnetOff = false
		f.warn(a, "卸载 rmnet_wlan 失败 (%v)，generic netlink RESET 也失败: %v", err, err2)
		return
	}
	if !f.rmnetOff {
		f.rmnetOff = true
		a.log("INFO", "VoWiFi: rmnet_wlan generic netlink RESET 成功（rmmod 不可用）")
	}
}

func unloadRmnetWlan() error {
	out, err := runWithTimeout(vowifiCmdTimeout, "", systemBin("rmmod"), "rmnet_wlan")
	if err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func hasUpRmnetReverse() bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp != 0 && strings.HasPrefix(ifi.Name, "r_rmnet_data") {
			return true
		}
	}
	return false
}

func (f *vowifiFixer) warn(a *app, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if msg == f.lastWarn {
		return
	}
	f.lastWarn = msg
	a.log("WARN", "VoWiFi: %s", msg)
}

func applyVowifiSysctls(a *app, f *vowifiFixer) {
	writeSysctl(a, f, "/proc/sys/net/ipv4/ip_forward", "1")
	writeSysctl(a, f, "/proc/sys/net/ipv4/conf/tun0/forwarding", "1")

	// r_rmnet_data* 可能晚于 sing-box 启动才创建/启用。
	dirs, _ := filepath.Glob("/proc/sys/net/ipv4/conf/r_rmnet_data*")
	for _, dir := range dirs {
		writeSysctl(a, f, filepath.Join(dir, "forwarding"), "1")
		writeSysctl(a, f, filepath.Join(dir, "accept_local"), "1")
		writeSysctl(a, f, filepath.Join(dir, "rp_filter"), "0")
	}
}

func writeSysctl(a *app, f *vowifiFixer, path, value string) {
	cur, err := os.ReadFile(path)
	if err != nil {
		return // 接口还没创建（或已消失），下个周期再补
	}
	if strings.TrimSpace(string(cur)) == value {
		return
	}
	if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
		f.warn(a, "写入 %s=%s 失败: %v", path, value, err)
		return
	}
	a.log("INFO", "VoWiFi: %s=%s", path, value)
}

func iptablesRun(ipt string, args ...string) ([]byte, error) {
	full := append([]string{"-w", "2"}, args...)
	return runWithTimeout(vowifiCmdTimeout, "", ipt, full...)
}

// syncVowifiChains 在进程首次应用时清理历史遗留的重复规则，建立唯一一份
// mangle/raw 链内容；之后只做 -C 检查，避免每次循环重置计数器。
func syncVowifiChains(a *app, f *vowifiFixer) bool {
	ipt := systemBin("iptables")

	_, _ = iptablesRun(ipt, "-t", "mangle", "-N", vowifiChain)
	for i := 0; i < 8; i++ {
		if _, err := iptablesRun(ipt, "-t", "mangle", "-D", "PREROUTING", "-j", vowifiChain); err != nil {
			break
		}
	}
	if out, err := iptablesRun(ipt, "-t", "mangle", "-F", vowifiChain); err != nil {
		f.warn(a, "iptables mangle 链初始化失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}
	markSpec := []string{
		"-i", "r_rmnet_data+", "-p", "udp", "-m", "multiport", "--dports", "500,4500",
		"-j", "MARK", "--set-xmark", vowifiMark,
	}
	if out, err := iptablesRun(ipt, append([]string{"-t", "mangle", "-A", vowifiChain}, markSpec...)...); err != nil {
		f.warn(a, "iptables MARK 规则添加失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}
	if out, err := iptablesRun(ipt, "-t", "mangle", "-I", "PREROUTING", "1", "-j", vowifiChain); err != nil {
		f.warn(a, "iptables mangle 挂载 PREROUTING 失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}

	_, _ = iptablesRun(ipt, "-t", "raw", "-N", vowifiRawChain)
	for i := 0; i < 8; i++ {
		if _, err := iptablesRun(ipt, "-t", "raw", "-D", "PREROUTING", "-j", vowifiRawChain); err != nil {
			break
		}
	}
	if out, err := iptablesRun(ipt, "-t", "raw", "-F", vowifiRawChain); err != nil {
		f.warn(a, "iptables raw 链初始化失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}
	for _, port := range []string{"500", "4500"} {
		spec := []string{"-i", replyIngress, "-p", "udp", "--sport", port, "-j", "DROP"}
		if out, err := iptablesRun(ipt, append([]string{"-t", "raw", "-A", vowifiRawChain}, spec...)...); err != nil {
			f.warn(a, "iptables raw DROP 规则添加失败: %v %s", err, strings.TrimSpace(string(out)))
			return false
		}
	}
	if out, err := iptablesRun(ipt, "-t", "raw", "-I", "PREROUTING", "1", "-j", vowifiRawChain); err != nil {
		f.warn(a, "iptables raw 挂载 PREROUTING 失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}

	a.log("INFO", "VoWiFi: 已同步 iptables 规则 (mangle mark / raw drop)")
	return true
}

func ensureVowifiMark(a *app, f *vowifiFixer) {
	ipt := systemBin("iptables")
	_, _ = iptablesRun(ipt, "-t", "mangle", "-N", vowifiChain)
	if _, err := iptablesRun(ipt, "-t", "mangle", "-C", "PREROUTING", "-j", vowifiChain); err != nil {
		if out, err := iptablesRun(ipt, "-t", "mangle", "-I", "PREROUTING", "1", "-j", vowifiChain); err != nil {
			f.warn(a, "iptables 挂载 PREROUTING 失败: %v %s", err, strings.TrimSpace(string(out)))
			return
		}
	}

	spec := []string{
		"-i", "r_rmnet_data+", "-p", "udp", "-m", "multiport", "--dports", "500,4500",
		"-j", "MARK", "--set-xmark", vowifiMark,
	}
	if _, err := iptablesRun(ipt, append([]string{"-t", "mangle", "-C", vowifiChain}, spec...)...); err == nil {
		return
	}
	if out, err := iptablesRun(ipt, append([]string{"-t", "mangle", "-A", vowifiChain}, spec...)...); err != nil {
		f.warn(a, "iptables MARK 规则添加失败: %v %s", err, strings.TrimSpace(string(out)))
		return
	}
	a.log("INFO", "VoWiFi: 已添加 r_rmnet_data+ UDP 500/4500 PREROUTING mark (%s)", vowifiMark)
}

// ensureVowifiRawDrop 让 tun0 上的 IKE 回包在进入本机输入栈前被丢掉，避免
// 没有 socket 时内核回 ICMP port unreachable；AF_PACKET 在 netfilter 之前已经拿到回包。
// syncVowifiChainsKeep 是 KEEP 模式的规则同步：只保留 mangle mark（作为
// rmnet_wlan 不可用时的兜底），不装 raw DROP；已有的 raw DROP 链会被拆除，
// 否则会把经 sing-box 回来的 ESP-in-UDP 丢掉，内核 XFRM 收不到下行 ESP。
func syncVowifiChainsKeep(a *app, f *vowifiFixer) bool {
	ipt := systemBin("iptables")

	_, _ = iptablesRun(ipt, "-t", "mangle", "-N", vowifiChain)
	for i := 0; i < 8; i++ {
		if _, err := iptablesRun(ipt, "-t", "mangle", "-D", "PREROUTING", "-j", vowifiChain); err != nil {
			break
		}
	}
	if out, err := iptablesRun(ipt, "-t", "mangle", "-F", vowifiChain); err != nil {
		f.warn(a, "iptables mangle 链初始化失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}
	markSpec := []string{
		"-i", "r_rmnet_data+", "-p", "udp", "-m", "multiport", "--dports", "500,4500",
		"-j", "MARK", "--set-xmark", vowifiMark,
	}
	if out, err := iptablesRun(ipt, append([]string{"-t", "mangle", "-A", vowifiChain}, markSpec...)...); err != nil {
		f.warn(a, "iptables MARK 规则添加失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}
	if out, err := iptablesRun(ipt, "-t", "mangle", "-I", "PREROUTING", "1", "-j", vowifiChain); err != nil {
		f.warn(a, "iptables mangle 挂载 PREROUTING 失败: %v %s", err, strings.TrimSpace(string(out)))
		return false
	}

	removeVowifiRawDrop(a, f)
	a.log("INFO", "VoWiFi: KEEP 模式规则已同步 (mangle mark, 无 raw drop)")
	return true
}

// removeVowifiRawDrop 幂等地把 raw PREROUTING 的 SINGBOX_VOWIFI_RAW 链拆下来并清空。
func removeVowifiRawDrop(a *app, f *vowifiFixer) {
	ipt := systemBin("iptables")
	removed := false
	for i := 0; i < 8; i++ {
		if _, err := iptablesRun(ipt, "-t", "raw", "-D", "PREROUTING", "-j", vowifiRawChain); err != nil {
			break
		}
		removed = true
	}
	if out, err := iptablesRun(ipt, "-t", "raw", "-F", vowifiRawChain); err == nil && removed {
		a.log("INFO", "VoWiFi: 已移除 raw DROP 链 %s (%s)", vowifiRawChain, strings.TrimSpace(string(out)))
	}
}

func ensureVowifiRawDropRemoved(a *app, f *vowifiFixer) {
	ipt := systemBin("iptables")
	if _, err := iptablesRun(ipt, "-t", "raw", "-C", "PREROUTING", "-j", vowifiRawChain); err != nil {
		return
	}
	removeVowifiRawDrop(a, f)
}

func ensureVowifiRawDrop(a *app, f *vowifiFixer) {
	ipt := systemBin("iptables")
	_, _ = iptablesRun(ipt, "-t", "raw", "-N", vowifiRawChain)
	if _, err := iptablesRun(ipt, "-t", "raw", "-C", "PREROUTING", "-j", vowifiRawChain); err != nil {
		if out, err := iptablesRun(ipt, "-t", "raw", "-I", "PREROUTING", "1", "-j", vowifiRawChain); err != nil {
			f.warn(a, "iptables raw 挂载 PREROUTING 失败: %v %s", err, strings.TrimSpace(string(out)))
			return
		}
	}
	added := false
	for _, port := range []string{"500", "4500"} {
		spec := []string{"-i", replyIngress, "-p", "udp", "--sport", port, "-j", "DROP"}
		if _, err := iptablesRun(ipt, append([]string{"-t", "raw", "-C", vowifiRawChain}, spec...)...); err == nil {
			continue
		}
		if out, err := iptablesRun(ipt, append([]string{"-t", "raw", "-A", vowifiRawChain}, spec...)...); err != nil {
			f.warn(a, "iptables raw DROP 规则添加失败: %v %s", err, strings.TrimSpace(string(out)))
			return
		}
		added = true
	}
	if added {
		a.log("INFO", "VoWiFi: 已添加 %s UDP 500/4500 回包 raw DROP", replyIngress)
	}
}

func ensureVowifiRoute(a *app, f *vowifiFixer) {
	ip := systemBin("ip")

	out, err := runWithTimeout(vowifiCmdTimeout, "", ip, "rule", "show")
	if err == nil && !hasVowifiRule(string(out)) {
		if o, err := runWithTimeout(vowifiCmdTimeout, "", ip, "rule", "add", "fwmark", vowifiMark, "lookup", vowifiTable, "priority", vowifiRulePriority); err != nil {
			f.warn(a, "ip rule 添加失败: %v %s", err, strings.TrimSpace(string(o)))
		}
	}

	if !dirExists("/sys/class/net/tun0") {
		return
	}
	out, err = runWithTimeout(vowifiCmdTimeout, "", ip, "route", "show", "table", vowifiTable)
	if err == nil && strings.Contains(string(out), "default") {
		return
	}
	if o, err := runWithTimeout(vowifiCmdTimeout, "", ip, "route", "add", "default", "dev", "tun0", "table", vowifiTable); err != nil &&
		!strings.Contains(string(o), "File exists") {
		f.warn(a, "ip route table %s 添加失败: %v %s", vowifiTable, err, strings.TrimSpace(string(o)))
	}
}

func hasVowifiRule(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "lookup "+vowifiTable) && strings.Contains(line, "0x400000") {
			return true
		}
	}
	return false
}

func disableIPAOffload(a *app, f *vowifiFixer) bool {
	ok := true
	if out, err := runWithTimeout(vowifiCmdTimeout, "", systemBin("settings"), "put", "global", "tether_offload_disabled", "1"); err != nil {
		f.warn(a, "settings tether_offload_disabled 失败: %v %s", err, strings.TrimSpace(string(out)))
		ok = false
	}
	// 只尝试停止名为 ipacm 的服务；不能停 vendor.ipacm：本机实测停掉它会
	// 导致 IPA WAN / IMS PDP 无法建立（modem 一直上报 pdpState=false）。
	if out, err := runWithTimeout(vowifiCmdTimeout, "", systemBin("stop"), "ipacm"); err != nil {
		msg := string(out)
		if !strings.Contains(msg, "Unable to stop service") && !strings.Contains(msg, "not found") {
			f.warn(a, "stop ipacm 失败: %v %s", err, strings.TrimSpace(msg))
			ok = false
		}
	}
	return ok
}

func systemBin(name string) string {
	if p := "/system/bin/" + name; fileExists(p) {
		return p
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

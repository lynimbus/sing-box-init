package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// giffgaff VoWiFi（高通 r_rmnet_data1，UDP 500/4500）修复。
//
// sing-box 的 auto_redirect 已经装好 tun0 / table 2022 的 mark 规则，这里补的是
// 基带反向网卡 r_rmnet_data* 特有的部分：
//   - sysctl：ip_forward、tun0/r_rmnet_data* forwarding、accept_local、rp_filter；
//   - mangle PREROUTING：给 r_rmnet_data+ 的 UDP 500/4500 打 input mark，
//     让它们命中 auto_redirect 的 `fwmark 0x400000/0x600000 lookup 2022` 进 tun0；
//   - 关闭高通 IPA 硬件卸载（ipacm + tether_offload_disabled）。
//
// 这些接口（tun0 / r_rmnet_data1）会在 Wi-Fi Calling PDN 建立后才出现，厂商也可能
// 重置 sysctl 或 iptables，所以全部幂等并周期重放。

const (
	vowifiInterval     = time.Second
	vowifiOffloadEvery = 30 * time.Second
	vowifiChain        = "SINGBOX_VOWIFI"
	vowifiMark         = "0x400000/0x600000"
	vowifiTable        = "2022"
	vowifiRulePriority = "9001"
	vowifiCmdTimeout   = 2 * time.Second
)

type vowifiFixer struct {
	lastApply   time.Time
	lastOffload time.Time
	lastWarn    string
}

// vowifiEnabled 默认只在 Android root 下启用；本地 test_local.sh 没有 /system/bin/iptables，
// 不会误改宿主机的网络配置。可用 SING_BOX_VOWIFI=0/1 显式覆盖。
func vowifiEnabled() bool {
	if v := os.Getenv("SING_BOX_VOWIFI"); v != "" {
		return v != "0" && v != "false"
	}
	return fileExists("/system/bin/iptables") && os.Geteuid() == 0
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

	applyVowifiSysctls(a, f)
	ensureVowifiMark(a, f)
	ensureVowifiRoute(a, f)
	if f.lastOffload.IsZero() || now.Sub(f.lastOffload) >= vowifiOffloadEvery {
		if disableIPAOffload(a, f) && f.lastOffload.IsZero() {
			a.log("INFO", "VoWiFi: 已关闭高通 IPA 硬件卸载 (ipacm / tether_offload_disabled=1)")
		}
		f.lastOffload = now
	}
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

	// r_rmnet_data1 可能晚于 sing-box 启动才创建；同时兼容其他 r_rmnet_data*。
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

func ensureVowifiMark(a *app, f *vowifiFixer) {
	ipt := systemBin("iptables")

	// 自建链，避免每次循环往 PREROUTING 里重复追加规则。
	_, _ = runWithTimeout(vowifiCmdTimeout, "", ipt, "-t", "mangle", "-N", vowifiChain)
	if _, err := runWithTimeout(vowifiCmdTimeout, "", ipt, "-t", "mangle", "-C", "PREROUTING", "-j", vowifiChain); err != nil {
		if out, err := runWithTimeout(vowifiCmdTimeout, "", ipt, "-t", "mangle", "-I", "PREROUTING", "1", "-j", vowifiChain); err != nil {
			f.warn(a, "iptables 挂载 PREROUTING 失败: %v %s", err, strings.TrimSpace(string(out)))
			return
		}
	}

	spec := []string{
		"-i", "r_rmnet_data+", "-p", "udp", "-m", "multiport", "--dports", "500,4500",
		"-j", "MARK", "--set-xmark", vowifiMark,
	}
	if _, err := runWithTimeout(vowifiCmdTimeout, "", ipt, append([]string{"-t", "mangle", "-C", vowifiChain}, spec...)...); err == nil {
		return
	}
	if out, err := runWithTimeout(vowifiCmdTimeout, "", ipt, append([]string{"-t", "mangle", "-A", vowifiChain}, spec...)...); err != nil {
		f.warn(a, "iptables MARK 规则添加失败: %v %s", err, strings.TrimSpace(string(out)))
		return
	}
	a.log("INFO", "VoWiFi: 已添加 r_rmnet_data+ UDP 500/4500 PREROUTING mark (%s)", vowifiMark)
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
	// 常见服务名是 ipacm；部分 ROM 用 vendor.ipacm，顺手一起停掉。
	for _, svc := range []string{"ipacm", "vendor.ipacm"} {
		if out, err := runWithTimeout(vowifiCmdTimeout, "", systemBin("stop"), svc); err != nil && svc == "ipacm" {
			f.warn(a, "stop %s 失败: %v %s", svc, err, strings.TrimSpace(string(out)))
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

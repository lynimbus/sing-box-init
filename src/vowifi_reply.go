package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

// vowifi-reply：sing-box 把 IKE 回包写进 tun0 后，目的 IP 是 wlan0 自己的本地地址，
// 内核 local 路由表会把它送进本机输入栈（没有 modem 的 socket），而不是送回基带。
// 这里用 AF_PACKET 在 netfilter 之前抓 tun0 上的 IKE 回包，原样注入基带侧接口
// （实测 IKE 从 r_rmnet_dataN 进来，回包应注入配对的 rmnet_dataN），保持 5 元组不变。
//
// 注意基带 IKE 的源端口不一定是 500/4500（实测为随机端口），只有目的端口是 500；
// 因此回包的源端口是 500/4500、目的端口是随机端口，matchIKE 必须接受任一端口命中。
//
// 配合 raw PREROUTING DROP（见 vowifi.go）：AF_PACKET 先看到包，netfilter 再把
// 本地栈那一份丢掉，避免本机回 ICMP port unreachable。

const (
	replyIngress = "tun0"

	afPacket     = 0x11
	ethPAll      = 0x0003
	ethPIP       = 0x0800
	ethPIP6      = 0x86dd
	packetHost   = 0
	replyTimeout = time.Second
)

func replyHtons(v uint16) uint16 { return (v<<8)&0xff00 | v>>8 }

func replyIfIndex(name string) (int, error) {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return 0, err
	}
	return ifi.Index, nil
}

// detectVowifiEgress 找到基带侧回包注入接口。实测回包必须从当前活跃的
// r_rmnet_dataN 本身注入（与 IKE 请求进来的接口/mux 相同）；注入到配对的
// rmnet_dataN（或尚未 UP 的反向接口）时 IKE 握手能过但后续 SIP 不生效。
// 可用 SING_BOX_VOWIFI_EGRESS 显式覆盖。
func detectVowifiEgress() (string, bool) {
	if v := os.Getenv("SING_BOX_VOWIFI_EGRESS"); v != "" {
		if _, err := replyIfIndex(v); err == nil {
			return v, true
		}
		return "", false
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", false
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp != 0 && strings.HasPrefix(ifi.Name, "r_rmnet_data") {
			return ifi.Name, true
		}
	}
	return "", false
}

func openReplySocket(ifname string, proto uint16) (int, int, error) {
	idx, err := replyIfIndex(ifname)
	if err != nil {
		return -1, 0, err
	}
	fd, err := syscall.Socket(afPacket, syscall.SOCK_RAW, int(replyHtons(proto)))
	if err != nil {
		return -1, 0, err
	}
	if err := syscall.Bind(fd, &syscall.SockaddrLinklayer{
		Protocol: replyHtons(proto),
		Ifindex:  idx,
	}); err != nil {
		syscall.Close(fd)
		return -1, 0, err
	}
	return fd, idx, nil
}

func replyIkePort(p uint16) bool { return p == 500 || p == 4500 }

// matchIKE 返回 IP 版本（4/6）：IP/UDP 且源端口或目的端口命中 500/4500。
func matchIKE(pkt []byte) int {
	if len(pkt) < 20 {
		return 0
	}
	switch pkt[0] >> 4 {
	case 4:
		ihl := int(pkt[0]&0x0f) * 4
		if ihl < 20 || len(pkt) < ihl+8 {
			return 0
		}
		if pkt[9] != 17 { // UDP
			return 0
		}
		if binary.BigEndian.Uint16(pkt[6:8])&0x1fff != 0 {
			return 0 // 非首片没有 UDP 头
		}
		sport := binary.BigEndian.Uint16(pkt[ihl : ihl+2])
		dport := binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])
		if !replyIkePort(sport) && !replyIkePort(dport) {
			return 0
		}
		return 4
	case 6:
		if len(pkt) < 40+8 {
			return 0
		}
		if pkt[6] != 17 { // 不处理扩展头
			return 0
		}
		sport := binary.BigEndian.Uint16(pkt[40:42])
		dport := binary.BigEndian.Uint16(pkt[42:44])
		if !replyIkePort(sport) && !replyIkePort(dport) {
			return 0
		}
		return 6
	}
	return 0
}

func csum16(sum uint32, b []byte) uint32 {
	for len(b) >= 2 {
		sum += uint32(b[0])<<8 | uint32(b[1])
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	return sum
}

func csumFold(sum uint32) uint16 {
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// fixIkeChecksum 重算 IP/UDP 校验和。sing-box 写入 tun0 的包可能带 CHECKSUM_PARTIAL
// （实测 UDP checksum 错误，只有正常转发出接口时才会被内核补算），AF_PACKET 提前拷走
// 注入 rmnet 后基带会因 UDP 校验和错误直接丢包，所以注入前必须重算。
func fixIkeChecksum(pkt []byte, ver int) {
	switch ver {
	case 4:
		ihl := int(pkt[0]&0x0f) * 4
		if ihl < 20 || len(pkt) < ihl+8 {
			return
		}
		// 首片且未分片时才能对完整 UDP 报文重算校验和。
		if binary.BigEndian.Uint16(pkt[6:8])&0x3fff == 0 {
			udp := pkt[ihl:]
			ulen := int(binary.BigEndian.Uint16(udp[4:6]))
			if ulen < 8 || ulen > len(udp) {
				ulen = len(udp)
			}
			udp[6], udp[7] = 0, 0
			sum := csum16(0, pkt[12:20])
			sum += 17 + uint32(ulen)
			sum = csum16(sum, udp[:ulen])
			c := csumFold(sum)
			if c == 0 {
				c = 0xffff
			}
			binary.BigEndian.PutUint16(udp[6:8], c)
		}
		pkt[10], pkt[11] = 0, 0
		binary.BigEndian.PutUint16(pkt[10:12], csumFold(csum16(0, pkt[:ihl])))
	case 6:
		if len(pkt) < 48 {
			return
		}
		udp := pkt[40:]
		ulen := int(binary.BigEndian.Uint16(udp[4:6]))
		if ulen < 8 || ulen > len(udp) {
			ulen = len(udp)
		}
		udp[6], udp[7] = 0, 0
		sum := csum16(0, pkt[8:40])
		sum += 17 + uint32(ulen>>16) + uint32(ulen&0xffff)
		sum = csum16(sum, udp[:ulen])
		c := csumFold(sum)
		if c == 0 {
			c = 0xffff
		}
		binary.BigEndian.PutUint16(udp[6:8], c)
	}
}

func replyIfaceSame(name string, idx int) bool {
	cur, err := replyIfIndex(name)
	return err == nil && cur == idx
}

// runVowifiReply 常驻后台：等 tun0 与活跃的 r_rmnet_dataN/rmnet_dataN 都出现后
// 开始转发，接口重建（sing-box 重启、IMS PDN 重连）时自动重新探测并打开 socket。
func runVowifiReply(a *app) {
	lastWarn := ""
	warn := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		if msg == lastWarn {
			return
		}
		lastWarn = msg
		a.log("WARN", "VoWiFi reply: %s", msg)
	}

	for {
		if _, err := replyIfIndex(replyIngress); err != nil {
			time.Sleep(replyTimeout)
			continue
		}
		egress, ok := detectVowifiEgress()
		if !ok {
			time.Sleep(replyTimeout / 2)
			continue
		}

		rx, rxIdx, err := openReplySocket(replyIngress, ethPAll)
		if err != nil {
			warn("打开 %s 失败: %v", replyIngress, err)
			time.Sleep(replyTimeout)
			continue
		}
		tv := syscall.Timeval{Sec: 1}
		_ = syscall.SetsockoptTimeval(rx, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)

		tx4, txIdx, err := openReplySocket(egress, ethPIP)
		if err != nil {
			warn("打开 %s (ipv4) 失败: %v", egress, err)
			syscall.Close(rx)
			time.Sleep(replyTimeout)
			continue
		}
		tx6, _, err := openReplySocket(egress, ethPIP6)
		if err != nil {
			tx6 = -1 // IPv6 可选
		}

		a.log("INFO", "VoWiFi: vowifi-reply 启动 (%s -> %s, ifindex %d)", replyIngress, egress, txIdx)
		forwarded := false
		serveVowifiReply(a, rx, tx4, tx6, rxIdx, txIdx, egress, &forwarded, warn)

		if tx6 >= 0 {
			syscall.Close(tx6)
		}
		syscall.Close(tx4)
		syscall.Close(rx)
		time.Sleep(replyTimeout)
	}
}

func serveVowifiReply(a *app, rx, tx4, tx6, rxIdx, txIdx int, egress string, forwarded *bool, warn func(string, ...any)) {
	buf := make([]byte, 65536)
	for {
		n, from, err := syscall.Recvfrom(rx, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				if !replyIfaceSame(replyIngress, rxIdx) || !replyIfaceSame(egress, txIdx) {
					return
				}
				if cur, ok := detectVowifiEgress(); !ok || cur != egress {
					return
				}
				continue
			}
			warn("recvfrom %s: %v", replyIngress, err)
			return
		}
		if sa, ok := from.(*syscall.SockaddrLinklayer); ok {
			// 只有用户态写进 tun0 的包是 PACKET_HOST；路由到 tun0 的出站包是 PACKET_OUTGOING。
			if sa.Pkttype != packetHost {
				continue
			}
		}
		pkt := buf[:n]
		ver := matchIKE(pkt)
		if ver == 0 {
			continue
		}
		fixIkeChecksum(pkt, ver)
		var sendErr error
		switch ver {
		case 4:
			sendErr = syscall.Sendto(tx4, pkt, 0, &syscall.SockaddrLinklayer{
				Protocol: replyHtons(ethPIP),
				Ifindex:  txIdx,
			})
		case 6:
			if tx6 < 0 {
				continue
			}
			sendErr = syscall.Sendto(tx6, pkt, 0, &syscall.SockaddrLinklayer{
				Protocol: replyHtons(ethPIP6),
				Ifindex:  txIdx,
			})
		}
		if sendErr != nil {
			warn("sendto %s: %v", egress, sendErr)
			continue
		}
		if !*forwarded {
			*forwarded = true
			a.log("INFO", "VoWiFi: 已转发首个 IKE 回包 (v%d len=%d -> %s)", ver, n, egress)
		}
	}
}

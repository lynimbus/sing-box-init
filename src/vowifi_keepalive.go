package main

import (
	"encoding/binary"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// 高通 AP 侧 XFRM 只在上层有包时才会产生外层 ESP，没有周期 ESP/NAT-T 保活。
// sing-box 的 UDP NAT（TUN 与出站共用的 udp_timeout）默认 5m，代理服务端的
// UDP NAT 会话通常也会在数分钟空闲后过期；一旦过期，ePDG 主动下行的
// SIP MESSAGE（短信验证码）就找不到 NAT 映射而被丢弃。
//
// 这里每 20s 用 raw IP 构造一个 RFC 7296 NAT-T 保活包（1 字节 0xff），
// 复用当前出站 ESP-in-UDP SA 的原地址/端口（192.168.2.2:<sport> -> ePDG:4500）。
// 它经 fwmark 路由进 tun0，持续刷新手机到 sing-box 的 UDP NAT 映射，并从代理
// 上游发给 ePDG，保持运营商侧 NAT-T 映射。真正下行 SMS/IWLAN SIP 是否可达，
// 仍需以设备端收到的 ESP/SIP 与 ImsSmsDispatcher 记录判断。

const (
	vowifiKeepaliveInterval = 20 * time.Second
	natTKeepalivePayload    = 0xff
	vowifiRouteMark         = 0x400000
)

type vowifiEncapSA struct {
	src, dst       [4]byte
	sport, dport   uint16
	hasOutputMark  bool
	hasEncap       bool
	srcV4, dstV4   bool
	encapTypeValid bool
}

// parseVowifiEncapSAs 解析 `ip xfrm state`，提取可用的 IPv4 ESP-in-UDP 出站 SA。
// 出站状态含 output-mark（或 sport!=4500 && dport==4500），入站状态的 dport 是
// 本地上层端口，不用于发送。
func parseVowifiEncapSAs(out string) []vowifiEncapSA {
	var states []vowifiEncapSA
	var cur vowifiEncapSA
	// 默认值：除非本块明确出现 src/dst 与 encap，否则不加入结果。
	finish := func() {
		if !cur.srcV4 || !cur.dstV4 || !cur.hasEncap || !cur.encapTypeValid {
			cur = vowifiEncapSA{}
			return
		}
		outbound := cur.hasOutputMark || (cur.sport != 0 && cur.sport != 4500 && cur.dport == 4500)
		if outbound && cur.sport != 0 && cur.dport != 0 {
			dup := false
			for _, s := range states {
				if s.src == cur.src && s.dst == cur.dst && s.sport == cur.sport && s.dport == cur.dport {
					dup = true
					break
				}
			}
			if !dup {
				states = append(states, cur)
			}
		}
		cur = vowifiEncapSA{}
	}

	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[0] == "src" && fields[2] == "dst" {
			finish()
			if ip := net.ParseIP(fields[1]).To4(); ip != nil {
				copy(cur.src[:], ip)
				cur.srcV4 = true
			}
			if ip := net.ParseIP(fields[3]).To4(); ip != nil {
				copy(cur.dst[:], ip)
				cur.dstV4 = true
			}
			continue
		}
		if strings.HasPrefix(line, "output-mark ") {
			cur.hasOutputMark = true
			continue
		}
		if len(fields) >= 6 && fields[0] == "encap" && fields[1] == "type" && fields[2] == "espinudp" {
			cur.hasEncap = true
			cur.encapTypeValid = true
			for i := 3; i+1 < len(fields); i++ {
				switch fields[i] {
				case "sport":
					if v, err := strconv.ParseUint(fields[i+1], 10, 16); err == nil {
						cur.sport = uint16(v)
					}
				case "dport":
					if v, err := strconv.ParseUint(fields[i+1], 10, 16); err == nil {
						cur.dport = uint16(v)
					}
				}
			}
		}
	}
	finish()
	return states
}

func onesComplementSum(b []byte) uint32 {
	var sum uint32
	for len(b) >= 2 {
		sum += uint32(b[0])<<8 | uint32(b[1])
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	return sum
}

func foldChecksum(sum uint32) uint16 {
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// buildNatTKeepalivePacket 返回完整的 IPv4 + UDP + 1 字节 0xff 报文。
func buildNatTKeepalivePacket(sa vowifiEncapSA) []byte {
	const ipLen = 20
	const udpLen = 8
	payload := []byte{natTKeepalivePayload}
	totalLen := ipLen + udpLen + len(payload)
	pkt := make([]byte, totalLen)

	// IPv4 header
	pkt[0] = 0x45
	pkt[1] = 0
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	binary.BigEndian.PutUint16(pkt[4:6], 0) // id
	binary.BigEndian.PutUint16(pkt[6:8], 0x4000)
	pkt[8] = 64
	pkt[9] = 17 // UDP
	copy(pkt[12:16], sa.src[:])
	copy(pkt[16:20], sa.dst[:])
	binary.BigEndian.PutUint16(pkt[10:12], foldChecksum(onesComplementSum(pkt[0:ipLen])))

	// UDP header
	binary.BigEndian.PutUint16(pkt[ipLen+0:ipLen+2], sa.sport)
	binary.BigEndian.PutUint16(pkt[ipLen+2:ipLen+4], sa.dport)
	binary.BigEndian.PutUint16(pkt[ipLen+4:ipLen+6], uint16(udpLen+len(payload)))
	copy(pkt[ipLen+udpLen:], payload)

	// UDP checksum with IPv4 pseudo header
	pseudo := make([]byte, 12+udpLen+len(payload))
	copy(pseudo[0:4], sa.src[:])
	copy(pseudo[4:8], sa.dst[:])
	pseudo[8] = 0
	pseudo[9] = 17
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(udpLen+len(payload)))
	copy(pseudo[12:], pkt[ipLen:])
	sum := foldChecksum(onesComplementSum(pseudo))
	if sum == 0 {
		sum = 0xffff
	}
	binary.BigEndian.PutUint16(pkt[ipLen+6:ipLen+8], sum)
	return pkt
}

func sendNatTKeepalive(sa vowifiEncapSA) error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_RAW, syscall.IPPROTO_RAW)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_HDRINCL, 1); err != nil {
		return err
	}
	// 与 auto_redirect/ensureVowifiRoute 的 fwmark 0x400000 一致，强制查表 2022
	// 走 tun0 进 sing-box；否则 root raw socket 会按厂商 wlan0 表直出漏到公网。
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_MARK, vowifiRouteMark); err != nil {
		return err
	}
	pkt := buildNatTKeepalivePacket(sa)
	err = syscall.Sendto(fd, pkt, 0, &syscall.SockaddrInet4{Addr: sa.dst})
	return err
}

// ensureVowifiKeepalive 在 KEEP 模式下周期发送 NAT-T 保活；没有出站 SA 时静默跳过。
func (f *vowifiFixer) ensureVowifiKeepalive(a *app, now time.Time) {
	if f.keepMode && !f.lastKeepalive.IsZero() && now.Sub(f.lastKeepalive) < vowifiKeepaliveInterval {
		return
	}
	f.lastKeepalive = now

	out, err := runWithTimeout(vowifiCmdTimeout, "", systemBin("ip"), "xfrm", "state")
	if err != nil {
		return
	}
	sas := parseVowifiEncapSAs(string(out))
	if len(sas) == 0 {
		return
	}
	sent := 0
	for _, sa := range sas {
		if err := sendNatTKeepalive(sa); err != nil {
			f.warn(a, "NAT-T 保活发送失败: %v", err)
			continue
		}
		sent++
		desc := net.IP(sa.src[:]).String() + ":" + strconv.Itoa(int(sa.sport)) + " -> " + net.IP(sa.dst[:]).String() + ":" + strconv.Itoa(int(sa.dport))
		if f.keepaliveDesc != desc {
			f.keepaliveDesc = desc
			a.log("INFO", "VoWiFi: NAT-T 保活已启动 %s (每 %s)", desc, vowifiKeepaliveInterval)
		}
	}
	if sent == 0 {
		return
	}
}

package main

import (
	"encoding/binary"
	"errors"
	"os"
	"syscall"
	"time"
)

// 高通 rmnet_wlan.ko 在 rmnet ingress rx_handler 阶段就截走 r_rmnet_data* 报文
// （早于 IP 栈 / netfilter PREROUTING），所以只在 iptables 里加 mark 永远命中不到。
// 它注册了 generic netlink family "RMNET_WLAN"，RESET 命令会调用
// rmnet_wlan_cleanup() 撤销 WLAN rx_handler 并清空 fwd_info/tuples，让报文回到正常 IP 栈。
//
// 这里直接说 netlink（不依赖外部 rmnet_wlan_ctl 二进制），并且周期重放：
// 厂商用户态可能在每次 Wi-Fi / IMS PDN 重连后重新下发配置。

const (
	nlNetlinkGeneric = 16
	nlGenlIDCtrl     = 0x10
	nlMsgError       = 2
	nlMsgDone        = 3
	nlCtrlCmdGetFam  = 3
	nlCtrlAttrFamID  = 1
	nlCtrlAttrFamNm  = 2

	rmnetWlanFamilyDefault = "RMNET_WLAN"
	rmnetWlanVer           = 1
	rmnetWlanCmdSetDev     = 3
	rmnetWlanCmdReset      = 9
	rmnetWlanAttrDev       = 2
	rmnetWlanAttrNetType   = 6
	rmnetWlanNetWlan       = 0

	nlFlagRequest = 0x1
	nlFlagAck     = 0x4
)

func nlAlign4(n int) int { return (n + 3) &^ 3 }

func nlPutAttr(dst []byte, typ uint16, data []byte) []byte {
	l := 4 + len(data)
	b := make([]byte, nlAlign4(l))
	binary.LittleEndian.PutUint16(b[0:2], uint16(l))
	binary.LittleEndian.PutUint16(b[2:4], typ)
	copy(b[4:], data)
	return append(dst, b...)
}

func nlParseAttrs(data []byte) (map[uint16][]byte, error) {
	out := make(map[uint16][]byte)
	for len(data) >= 4 {
		l := int(binary.LittleEndian.Uint16(data[0:2]))
		t := binary.LittleEndian.Uint16(data[2:4])
		if l < 4 || l > len(data) {
			return nil, errors.New("bad nlattr length")
		}
		out[t] = data[4:l]
		next := nlAlign4(l)
		if next > len(data) {
			break
		}
		data = data[next:]
	}
	return out, nil
}

func nlSend(fd int, msgType uint16, flags uint16, seq uint32, payload []byte) error {
	buf := make([]byte, 16+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(buf)))
	binary.LittleEndian.PutUint16(buf[4:6], msgType)
	binary.LittleEndian.PutUint16(buf[6:8], flags)
	binary.LittleEndian.PutUint32(buf[8:12], seq)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(os.Getpid()))
	copy(buf[16:], payload)
	return syscall.Sendto(fd, buf, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK})
}

func nlRecv(fd int, wantSeq uint32) ([]byte, uint16, error) {
	buf := make([]byte, 8192)
	for {
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return nil, 0, err
		}
		data := buf[:n]
		for len(data) >= 16 {
			l := int(binary.LittleEndian.Uint32(data[0:4]))
			if l < 16 || l > len(data) {
				break
			}
			typ := binary.LittleEndian.Uint16(data[4:6])
			seq := binary.LittleEndian.Uint32(data[8:12])
			payload := data[16:l]
			if seq == wantSeq {
				if typ == nlMsgError {
					if len(payload) < 4 {
						return nil, typ, errors.New("short NLMSG_ERROR")
					}
					code := int32(binary.LittleEndian.Uint32(payload[0:4]))
					if code == 0 {
						return nil, typ, nil // ACK
					}
					return nil, typ, syscall.Errno(-code)
				}
				return payload, typ, nil
			}
			next := nlAlign4(l)
			if next >= len(data) {
				break
			}
			data = data[next:]
		}
	}
}

func openGenl() (int, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, nlNetlinkGeneric)
	if err != nil {
		return -1, err
	}
	// 防止内核无响应时把 watchdog 的 tick 卡死。
	tv := syscall.Timeval{Sec: 1}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Pid:    uint32(os.Getpid()),
	}); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}

func resolveRmnetWlanFamily(fd int) (uint16, error) {
	familyName := os.Getenv("RMNET_WLAN_FAMILY")
	if familyName == "" {
		familyName = rmnetWlanFamilyDefault
	}
	payload := make([]byte, 4)
	payload[0] = nlCtrlCmdGetFam
	payload[1] = 1
	payload = nlPutAttr(payload, nlCtrlAttrFamNm, append([]byte(familyName), 0))
	seq := uint32(time.Now().UnixNano())
	if err := nlSend(fd, nlGenlIDCtrl, nlFlagRequest|nlFlagAck, seq, payload); err != nil {
		return 0, err
	}
	resp, typ, err := nlRecv(fd, seq)
	if err != nil {
		return 0, err
	}
	if typ == nlMsgDone {
		return 0, os.ErrNotExist
	}
	if len(resp) < 4 {
		return 0, errors.New("short genl family reply")
	}
	attrs, err := nlParseAttrs(resp[4:])
	if err != nil {
		return 0, err
	}
	id, ok := attrs[nlCtrlAttrFamID]
	if !ok || len(id) < 2 {
		return 0, os.ErrNotExist
	}
	return binary.LittleEndian.Uint16(id[0:2]), nil
}

func genlCommand(fd int, fam uint16, cmd uint8) ([]byte, uint16, error) {
	payload := []byte{cmd, rmnetWlanVer, 0, 0}
	seq := uint32(time.Now().UnixNano())
	if err := nlSend(fd, fam, nlFlagRequest|nlFlagAck, seq, payload); err != nil {
		return nil, 0, err
	}
	return nlRecv(fd, seq)
}

func resetRmnetWlan() error {
	fd, err := openGenl()
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	fam, err := resolveRmnetWlanFamily(fd)
	if err != nil {
		return err
	}
	_, _, err = genlCommand(fd, fam, rmnetWlanCmdReset)
	return err
}

// setRmnetWlanDev 通过 RMNET_WLAN SET_DEV 命令把 WLAN 侧转发目标改成指定网卡。
// 默认厂商设置为 wlan0；改为 tun0 后，r_rmnet_data* 上行会被 rmnet_wlan 直接
// dst_output 到 tun0 交给 sing-box，同时 tun0 上的回包仍由 rmnet_wlan rx_handler
// 按 fwd_info/tuple 转发回基带，无需卸载模块。
func setRmnetWlanDev(name string, netType uint8) error {
	fd, err := openGenl()
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	fam, err := resolveRmnetWlanFamily(fd)
	if err != nil {
		return err
	}
	payload := []byte{rmnetWlanCmdSetDev, rmnetWlanVer, 0, 0}
	payload = nlPutAttr(payload, rmnetWlanAttrDev, append([]byte(name), 0))
	payload = nlPutAttr(payload, rmnetWlanAttrNetType, []byte{netType})
	seq := uint32(time.Now().UnixNano())
	if err := nlSend(fd, fam, nlFlagRequest|nlFlagAck, seq, payload); err != nil {
		return err
	}
	_, _, err = nlRecv(fd, seq)
	return err
}

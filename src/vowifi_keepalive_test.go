package main

import (
	"encoding/binary"
	"testing"
)

const sampleXfrmState = `src 198.51.100.10 dst 192.0.2.2
	proto esp spi 0xe131904c reqid 0 mode tunnel
	replay-window 0 flag af-unspec
	auth-trunc hmac(sha512) 0x00 256
	enc cbc(aes) 0x00
	encap type espinudp sport 4500 dport 43199 addr 0.0.0.0
	anti-replay context: seq 0x0, oseq 0x0, bitmap 0x00000000
src 192.0.2.2 dst 198.51.100.10
	proto esp spi 0x03c506ca reqid 0 mode tunnel
	replay-window 0 flag nopmtudisc af-unspec
	output-mark 0x20000
	encap type espinudp sport 43199 dport 4500 addr 0.0.0.0
	anti-replay context: seq 0x0, oseq 0x6b, bitmap 0x00000000
`

func TestParseVowifiEncapSAsOutbound(t *testing.T) {
	sas := parseVowifiEncapSAs(sampleXfrmState)
	if len(sas) != 1 {
		t.Fatalf("want 1 outbound SA, got %d", len(sas))
	}
	sa := sas[0]
	if got := [4]byte(sa.src); got != [4]byte{192, 0, 2, 2} {
		t.Fatalf("unexpected src %v", got)
	}
	if got := [4]byte(sa.dst); got != [4]byte{198, 51, 100, 10} {
		t.Fatalf("unexpected dst %v", got)
	}
	if sa.sport != 43199 || sa.dport != 4500 {
		t.Fatalf("unexpected ports %d -> %d", sa.sport, sa.dport)
	}
	if len(parseVowifiEncapSAs("")) != 0 {
		t.Fatal("empty output should parse to zero SAs")
	}
}

func TestBuildNatTKeepalivePacket(t *testing.T) {
	sa := vowifiEncapSA{
		src: [4]byte{192, 0, 2, 2}, dst: [4]byte{198, 51, 100, 10},
		sport: 43199, dport: 4500,
	}
	pkt := buildNatTKeepalivePacket(sa)
	if len(pkt) != 29 {
		t.Fatalf("packet len = %d, want 29", len(pkt))
	}
	if pkt[0]>>4 != 4 || pkt[9] != 17 {
		t.Fatalf("bad IP header: version=%d proto=%d", pkt[0]>>4, pkt[9])
	}
	if got := binary.BigEndian.Uint16(pkt[2:4]); got != 29 {
		t.Fatalf("total len field = %d", got)
	}
	if foldChecksum(onesComplementSum(pkt[:20])) != 0 {
		t.Fatal("invalid IPv4 header checksum")
	}
	if binary.BigEndian.Uint16(pkt[20:22]) != 43199 ||
		binary.BigEndian.Uint16(pkt[22:24]) != 4500 ||
		binary.BigEndian.Uint16(pkt[24:26]) != 9 {
		t.Fatal("unexpected UDP header")
	}
	if pkt[28] != 0xff {
		t.Fatalf("payload = %#x, want 0xff", pkt[28])
	}
	pseudo := make([]byte, 12+9)
	copy(pseudo[0:4], sa.src[:])
	copy(pseudo[4:8], sa.dst[:])
	pseudo[9] = 17
	binary.BigEndian.PutUint16(pseudo[10:12], 9)
	copy(pseudo[12:], pkt[20:])
	if foldChecksum(onesComplementSum(pseudo)) != 0 {
		t.Fatal("invalid UDP checksum")
	}
}

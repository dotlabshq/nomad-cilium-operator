package dnsmsg

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func TestParseQuery(t *testing.T) {
	msg, err := NewQuery(0x1234, "Org.", TypeA)
	if err != nil {
		t.Fatal(err)
	}
	q, err := Parse(msg)
	if err != nil {
		t.Fatal(err)
	}
	if q.ID != 0x1234 || !q.RD || q.Opcode != 0 || len(q.Labels) != 1 || q.Labels[0] != "org" ||
		q.Type != TypeA || q.Class != ClassIN || q.End != len(msg) || q.EDNS || q.MaxResponse() != 512 || q.Name() != "org." {
		t.Errorf("query = %+v", q)
	}

	multi, _ := NewQuery(1, "api.stripe.com", TypeAAAA)
	if q, err := Parse(multi); err != nil || len(q.Labels) != 3 || q.Name() != "api.stripe.com." {
		t.Errorf("multi-label = %+v, %v", q, err)
	}
	root, _ := NewQuery(1, ".", TypeNS)
	if q, err := Parse(root); err != nil || len(q.Labels) != 0 || q.Name() != "." {
		t.Errorf("root = %+v, %v", q, err)
	}
}

func TestParseRefuses(t *testing.T) {
	good, _ := NewQuery(1, "org", TypeA)
	for name, msg := range map[string][]byte{
		"short":       good[:5],
		"response":    func() []byte { b := append([]byte(nil), good...); b[2] |= 0x80; return b }(),
		"two qs":      func() []byte { b := append([]byte(nil), good...); b[5] = 2; return b }(),
		"pointer":     append(append(append([]byte(nil), good[:12]...), 0xC0, 0x0C), 0, 1, 0, 1),
		"label > 63":  append(append([]byte(nil), good[:12]...), 64),
		"no type":     good[:len(good)-3],
		"unended":     append(append([]byte(nil), good[:12]...), 3, 'o', 'r', 'g'),
		"long labels": longName(),
	} {
		if _, err := Parse(msg); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func longName() []byte {
	b, _ := NewQuery(1, "org", TypeA)
	b = b[:12]
	for i := 0; i < 5; i++ {
		b = append(b, 60)
		for j := 0; j < 60; j++ {
			b = append(b, 'a')
		}
	}
	return append(b, 0, 0, 1, 0, 1)
}

func withOPT(msg []byte, size uint16) []byte {
	b := append([]byte(nil), msg...)
	binary.BigEndian.PutUint16(b[10:], 1)
	b = append(b, 0, 0, byte(TypeOPT))
	b = binary.BigEndian.AppendUint16(b, size)
	return append(b, 0, 0, 0, 0, 0, 0)
}

func TestEDNSAndReply(t *testing.T) {
	plain, _ := NewQuery(7, "org", TypeA)
	msg := withOPT(plain, 4096)
	q, err := Parse(msg)
	if err != nil || !q.EDNS || q.UDPSize != 4096 || q.MaxResponse() != 4096 {
		t.Fatalf("edns query = %+v, %v", q, err)
	}
	ips := []netip.Addr{netip.MustParseAddr("10.250.1.7"), netip.MustParseAddr("::ffff:10.250.1.8"), netip.MustParseAddr("fd00::1")}
	resp := Reply(q, msg, RcodeSuccess, true, ips, 5, q.MaxResponse())
	if !IsResponse(resp, 7) || Rcode(resp) != RcodeSuccess || resp[2]&0x04 == 0 || resp[2]&0x01 == 0 || resp[3]&0x80 == 0 {
		t.Errorf("flags: % x", resp[:4])
	}
	got, err := Answers(resp)
	if err != nil || len(got) != 2 || got[0].String() != "10.250.1.7" || got[1].String() != "10.250.1.8" {
		t.Errorf("answers = %v, %v", got, err)
	}
	if ttls := TTLs(resp); len(ttls) != 2 || ttls[0] != 5 {
		t.Errorf("ttls = %v", ttls)
	}
	if binary.BigEndian.Uint16(resp[10:]) != 1 || binary.BigEndian.Uint16(resp[8:]) != 0 {
		t.Errorf("want one OPT and no authority: % x", resp[:12])
	}
	// The reply parses as a message with the same question.
	if string(resp[12:q.End]) != string(msg[12:q.End]) {
		t.Error("question not copied")
	}
}

func TestReplyFitsTheLimit(t *testing.T) {
	msg, _ := NewQuery(9, "org", TypeA)
	q, _ := Parse(msg)
	var ips []netip.Addr
	for i := 0; i < 100; i++ {
		ips = append(ips, netip.AddrFrom4([4]byte{10, 250, 1, byte(i)}))
	}
	resp := Reply(q, msg, RcodeSuccess, true, ips, 5, q.MaxResponse())
	if len(resp) > 512 {
		t.Errorf("reply is %d bytes", len(resp))
	}
	got, _ := Answers(resp)
	if len(got) != (512-12-len(msg[12:]))/16 {
		t.Errorf("%d answers", len(got))
	}
	if resp[2]&0x02 != 0 {
		t.Error("TC set: the reply is cut to fit, not truncated")
	}
	full := Reply(q, msg, RcodeSuccess, true, ips, 5, 0)
	if got, _ := Answers(full); len(got) != 100 {
		t.Errorf("TCP reply has %d answers", len(got))
	}
}

func TestNXDomainHasNoSOA(t *testing.T) {
	msg, _ := NewQuery(3, "nope", TypeA)
	q, _ := Parse(msg)
	resp := Reply(q, msg, RcodeNXDomain, true, nil, 0, 512)
	if Rcode(resp) != RcodeNXDomain || binary.BigEndian.Uint16(resp[6:]) != 0 || binary.BigEndian.Uint16(resp[8:]) != 0 {
		t.Errorf("nxdomain = % x", resp)
	}
}

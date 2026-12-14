// Package dnsmsg reads and writes the small part of the DNS wire format the
// names resolver needs: one question in, a header, the question and A records
// out. Everything else is forwarded as raw bytes and never parsed. It exists
// so the operator has no third-party dependencies.
package dnsmsg

import (
	"encoding/binary"
	"errors"
	"net/netip"
)

// Record types and classes.
const (
	TypeA    uint16 = 1
	TypeNS   uint16 = 2
	TypeAAAA uint16 = 28
	TypeOPT  uint16 = 41
	TypeANY  uint16 = 255
	ClassIN  uint16 = 1
)

// Response codes.
const (
	RcodeSuccess  = 0
	RcodeFormErr  = 1
	RcodeServFail = 2
	RcodeNXDomain = 3
	RcodeNotImp   = 4
	RcodeRefused  = 5
)

// HeaderLen is the length of the fixed DNS header.
const HeaderLen = 12

// MaxUDP is the largest UDP response sent when the asker did not offer a
// larger size with EDNS.
const MaxUDP = 512

// ednsSize is the UDP size this resolver advertises in its own OPT record
// (the DNS flag day 2020 value).
const ednsSize = 1232

// Errors returned by Parse.
var (
	ErrShort   = errors.New("dns: message too short")
	ErrNoQuery = errors.New("dns: not a query with exactly one question")
	ErrName    = errors.New("dns: malformed question name")
)

// Query is a parsed question.
type Query struct {
	ID     uint16
	Opcode uint8
	RD     bool
	// Labels are the question name's labels, lower-cased (ASCII), without
	// the root. "org." has one label; "." has none.
	Labels []string
	Type   uint16
	Class  uint16
	// End is the offset just past the question in the message.
	End int
	// EDNS reports an OPT record in the additional section; UDPSize is the
	// size it offers.
	EDNS    bool
	UDPSize uint16
}

// Name returns the question name in presentation form, with the final dot.
func (q Query) Name() string {
	if len(q.Labels) == 0 {
		return "."
	}
	n := ""
	for _, l := range q.Labels {
		n += l + "."
	}
	return n
}

// MaxResponse is the largest response the asker accepts over UDP.
func (q Query) MaxResponse() int {
	if q.EDNS && int(q.UDPSize) > MaxUDP {
		return int(q.UDPSize)
	}
	return MaxUDP
}

// ID returns the message id of a raw message, or 0 when it is too short.
func ID(msg []byte) uint16 {
	if len(msg) < 2 {
		return 0
	}
	return binary.BigEndian.Uint16(msg)
}

// IsResponse reports whether msg is a DNS response with the given id.
func IsResponse(msg []byte, id uint16) bool {
	return len(msg) >= HeaderLen && ID(msg) == id && msg[2]&0x80 != 0
}

// Rcode returns the response code of a raw message.
func Rcode(msg []byte) int {
	if len(msg) < HeaderLen {
		return -1
	}
	return int(msg[3] & 0x0f)
}

// Parse reads a query with exactly one question. Name compression is refused
// in the question: a query has nothing to point back to.
func Parse(msg []byte) (Query, error) {
	if len(msg) < HeaderLen {
		return Query{}, ErrShort
	}
	var q Query
	q.ID = binary.BigEndian.Uint16(msg[0:])
	flags := binary.BigEndian.Uint16(msg[2:])
	if flags&0x8000 != 0 { // QR: a response, not a query
		return Query{}, ErrNoQuery
	}
	q.Opcode = uint8(flags>>11) & 0x0f
	q.RD = flags&0x0100 != 0
	qd := binary.BigEndian.Uint16(msg[4:])
	an := binary.BigEndian.Uint16(msg[6:])
	ns := binary.BigEndian.Uint16(msg[8:])
	ar := binary.BigEndian.Uint16(msg[10:])
	if qd != 1 {
		return Query{}, ErrNoQuery
	}

	off := HeaderLen
	total := 0
	for {
		if off >= len(msg) {
			return Query{}, ErrName
		}
		n := int(msg[off])
		off++
		if n == 0 {
			break
		}
		if n > 63 || off+n > len(msg) { // 0xC0: a pointer, or a bad length
			return Query{}, ErrName
		}
		total += n + 1
		if total > 254 {
			return Query{}, ErrName
		}
		q.Labels = append(q.Labels, lower(msg[off:off+n]))
		off += n
	}
	if off+4 > len(msg) {
		return Query{}, ErrShort
	}
	q.Type = binary.BigEndian.Uint16(msg[off:])
	q.Class = binary.BigEndian.Uint16(msg[off+2:])
	off += 4
	q.End = off

	// EDNS: look for an OPT record. Queries carry no answer or authority
	// records; if one does, EDNS is simply not used for the reply.
	if an == 0 && ns == 0 {
		for i := 0; i < int(ar); i++ {
			if off+11 > len(msg) {
				break
			}
			// A record's owner name; OPT's is the root (one zero byte).
			if msg[off] != 0 {
				break
			}
			typ := binary.BigEndian.Uint16(msg[off+1:])
			class := binary.BigEndian.Uint16(msg[off+3:])
			rdlen := int(binary.BigEndian.Uint16(msg[off+9:]))
			if typ == TypeOPT {
				q.EDNS = true
				q.UDPSize = class
				break
			}
			off += 11 + rdlen
		}
	}
	return q, nil
}

func lower(b []byte) string {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return string(out)
}

// FormErr builds a FORMERR response to a message that is not a query this
// resolver accepts, or nil when the message must not be answered at all:
// shorter than a header, or itself a response (answering it could start a
// loop).
func FormErr(msg []byte) []byte {
	if len(msg) < HeaderLen || msg[2]&0x80 != 0 {
		return nil
	}
	out := make([]byte, HeaderLen)
	copy(out, msg[:2])
	opcode := msg[2] & 0x78
	rd := msg[2] & 0x01
	out[2] = 0x80 | opcode | rd  // QR, opcode, RD
	out[3] = 0x80 | RcodeFormErr // RA
	return out
}

// Reply builds a response to q, whose raw message is msg. It copies the
// question, sets the response code and adds an A record for every IPv4
// address in ips, as many as fit in max bytes (0: no limit beyond 64 KiB).
// The question name of every record is a pointer to the question. aa sets the
// authoritative flag.
func Reply(q Query, msg []byte, rcode int, aa bool, ips []netip.Addr, ttl uint32, max int) []byte {
	if max <= 0 || max > 65535 {
		max = 65535
	}
	question := msg[HeaderLen:q.End]
	optLen := 0
	if q.EDNS {
		optLen = 11
	}
	room := max - HeaderLen - len(question) - optLen
	const recLen = 16 // pointer 2, type 2, class 2, ttl 4, rdlength 2, address 4
	var a []netip.Addr
	for _, ip := range ips {
		if !ip.Is4() && !ip.Is4In6() {
			continue
		}
		if room < recLen {
			break
		}
		a = append(a, ip.Unmap())
		room -= recLen
	}

	out := make([]byte, HeaderLen, HeaderLen+len(question)+len(a)*recLen+optLen)
	binary.BigEndian.PutUint16(out[0:], q.ID)
	flags := uint16(0x8000) | uint16(q.Opcode&0x0f)<<11 | 0x0080 | uint16(rcode&0x0f) // QR, opcode, RA, rcode
	if aa {
		flags |= 0x0400
	}
	if q.RD {
		flags |= 0x0100
	}
	binary.BigEndian.PutUint16(out[2:], flags)
	binary.BigEndian.PutUint16(out[4:], 1)
	binary.BigEndian.PutUint16(out[6:], uint16(len(a)))
	if q.EDNS {
		binary.BigEndian.PutUint16(out[10:], 1)
	}
	out = append(out, question...)
	for _, ip := range a {
		v := ip.As4()
		out = append(out, 0xC0, HeaderLen, 0, byte(TypeA), 0, byte(ClassIN))
		out = binary.BigEndian.AppendUint32(out, ttl)
		out = append(out, 0, 4, v[0], v[1], v[2], v[3])
	}
	if q.EDNS {
		out = append(out, 0, 0, byte(TypeOPT))
		out = binary.BigEndian.AppendUint16(out, ednsSize)
		out = append(out, 0, 0, 0, 0, 0, 0) // extended rcode, version, flags, rdlength
	}
	return out
}

// NewQuery builds a query for name (presentation form, "." for the root)
// with recursion desired. It is used by the probes.
func NewQuery(id uint16, name string, qtype uint16) ([]byte, error) {
	out := make([]byte, HeaderLen, HeaderLen+len(name)+6)
	binary.BigEndian.PutUint16(out[0:], id)
	binary.BigEndian.PutUint16(out[2:], 0x0100)
	binary.BigEndian.PutUint16(out[4:], 1)
	label := []byte{}
	flush := func() error {
		if len(label) == 0 || len(label) > 63 {
			return ErrName
		}
		out = append(out, byte(len(label)))
		out = append(out, label...)
		label = label[:0]
		return nil
	}
	if name != "." && name != "" {
		for i := 0; i < len(name); i++ {
			if name[i] == '.' {
				if err := flush(); err != nil {
					return nil, err
				}
				continue
			}
			label = append(label, name[i])
		}
		if len(label) > 0 {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	out = append(out, 0)
	out = binary.BigEndian.AppendUint16(out, qtype)
	out = binary.BigEndian.AppendUint16(out, ClassIN)
	return out, nil
}

// Answers returns the IPv4 addresses of the A records in a response. It
// follows name compression only as far as needed to skip names.
func Answers(msg []byte) ([]netip.Addr, error) {
	if len(msg) < HeaderLen {
		return nil, ErrShort
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	an := int(binary.BigEndian.Uint16(msg[6:]))
	off := HeaderLen
	skipName := func() error {
		for {
			if off >= len(msg) {
				return ErrName
			}
			n := int(msg[off])
			switch {
			case n == 0:
				off++
				return nil
			case n&0xC0 == 0xC0:
				off += 2
				return nil
			case n > 63:
				return ErrName
			}
			off += 1 + n
		}
	}
	for i := 0; i < qd; i++ {
		if err := skipName(); err != nil {
			return nil, err
		}
		off += 4
	}
	var out []netip.Addr
	for i := 0; i < an; i++ {
		if err := skipName(); err != nil {
			return nil, err
		}
		if off+10 > len(msg) {
			return nil, ErrShort
		}
		typ := binary.BigEndian.Uint16(msg[off:])
		rdlen := int(binary.BigEndian.Uint16(msg[off+8:]))
		off += 10
		if off+rdlen > len(msg) {
			return nil, ErrShort
		}
		if typ == TypeA && rdlen == 4 {
			out = append(out, netip.AddrFrom4([4]byte(msg[off:off+4])))
		}
		off += rdlen
	}
	return out, nil
}

// TTLs returns the TTL of every answer record (for tests and probes).
func TTLs(msg []byte) []uint32 {
	if len(msg) < HeaderLen {
		return nil
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	an := int(binary.BigEndian.Uint16(msg[6:]))
	off := HeaderLen
	skip := func() bool {
		for off < len(msg) {
			n := int(msg[off])
			if n == 0 {
				off++
				return true
			}
			if n&0xC0 == 0xC0 {
				off += 2
				return true
			}
			off += 1 + n
		}
		return false
	}
	for i := 0; i < qd; i++ {
		if !skip() {
			return nil
		}
		off += 4
	}
	var out []uint32
	for i := 0; i < an; i++ {
		if !skip() || off+10 > len(msg) {
			return out
		}
		out = append(out, binary.BigEndian.Uint32(msg[off+4:]))
		off += 10 + int(binary.BigEndian.Uint16(msg[off+8:]))
	}
	return out
}

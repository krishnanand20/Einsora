package vmnet

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

const (
	// dnsIdle is how long a guest's DNS connection waits for its next question, and dnsTimeout how
	// long each of this machine's resolvers gets to answer one.
	dnsIdle    = 10 * time.Second
	dnsTimeout = 4 * time.Second
	maxMessage = 64 << 10
	// minDatagram is the most every DNS client takes in a datagram, and maxDatagram the most sent in
	// one, which fits in a packet anywhere.
	minDatagram = 512
	maxDatagram = 1232
)

// publicIPv6 has every public IPv6 address.
var publicIPv6 = netip.MustParsePrefix("2000::/3")

// nearby are the zones set aside for names on a machine's own networks, and those that are used for them
// all the same (RFC 6762, appendix G).
var nearby = []string{"local", "localhost", "internal", "home.arpa", "lan", "home", "corp", "intranet", "private"}

// systemResolvers are the DNS servers in a resolv.conf, which macOS keeps up to date.
func systemResolvers(path string) []netip.AddrPort {
	raw, err := os.ReadFile(path) //nolint:gosec // the system's resolv.conf
	if err != nil {
		return nil
	}
	var out []netip.AddrPort
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		if a, err := netip.ParseAddr(f[1]); err == nil {
			out = append(out, netip.AddrPortFrom(a, 53))
		}
	}
	return out
}

// dnsUDP answers a guest's questions on one UDP flow.
func (n *Network) dnsUDP(c net.Conn) {
	b := make([]byte, maxMessage)
	for {
		if c.SetReadDeadline(time.Now().Add(dnsIdle)) != nil {
			return
		}
		size, err := c.Read(b)
		if err != nil {
			return
		}
		if answer := n.answer(b[:size], "udp"); answer != nil {
			_, _ = c.Write(answer)
		}
	}
}

// dnsTCP answers a guest's questions on one TCP connection, each message after its length.
func (n *Network) dnsTCP(c net.Conn) {
	r := bufio.NewReader(c)
	for {
		if c.SetDeadline(time.Now().Add(dnsIdle)) != nil {
			return
		}
		question, err := readMessage(r)
		if err != nil {
			return
		}
		answer := n.answer(question, "tcp")
		if answer == nil || writeMessage(c, answer) != nil {
			return
		}
	}
}

func readMessage(r io.Reader) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err := io.ReadFull(r, b)
	return b, err
}

func writeMessage(w io.Writer, b []byte) error {
	if len(b) >= maxMessage {
		return errors.New("a DNS message is too long")
	}
	_, err := w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(b))), b...)) //nolint:gosec // checked above
	return err
}

// ordinary are the record types a guest can ask for. Anything else that a resolver might do for this
// machine, such as copying a whole zone or changing one, it doesn't do for a guest.
var ordinary = []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypeCNAME, dnsmessage.TypeMX, dnsmessage.TypeNS, dnsmessage.TypePTR,
	dnsmessage.TypeSOA, dnsmessage.TypeSRV, dnsmessage.TypeTXT, dnsmessage.TypeSVCB, dnsmessage.TypeHTTPS,
	35 /* NAPTR */, 44 /* SSHFP */, 52 /* TLSA */, 257 /* CAA */}

// answer is the reply to one of the guest's questions, or nil for something that isn't one. This
// machine's own resolvers answer it, but nothing the guest wrote is passed to them except the name and
// type it asks for, and nothing they wrote is passed to the guest except the records it asked for. Nor
// does it learn addresses on the networks here: names without a dot and private addresses aren't asked
// about, and a name with a private address doesn't exist for it. A resolver that also knows private names
// in public zones still tells it their other records.
func (n *Network) answer(question []byte, network string) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(question)
	if err != nil || h.Response {
		return nil
	}
	r := reply{Header: dnsmessage.Header{ID: h.ID, Response: true, OpCode: h.OpCode, RecursionDesired: h.RecursionDesired, RecursionAvailable: true}, limit: maxMessage - 1}
	if h.OpCode != 0 { // not a question: NOTIFY or UPDATE, for one
		return r.fail(dnsmessage.RCodeNotImplemented)
	}
	qs, err := p.AllQuestions()
	if err != nil || len(qs) != 1 {
		return r.fail(dnsmessage.RCodeFormatError)
	}
	r.Questions = qs
	room, extended := extension(&p)
	if r.extended = extended; network == "udp" {
		r.limit = min(max(room, minDatagram), maxDatagram)
	}
	q := qs[0]
	switch {
	case q.Class != dnsmessage.ClassINET || !slices.Contains(ordinary, q.Type):
		return r.fail(dnsmessage.RCodeNotImplemented)
	case n.isPrivate(q):
		return r.fail(dnsmessage.RCodeNameError)
	}
	for _, server := range n.cfg.Resolvers() {
		m, err := n.ask(q, network, server)
		if err != nil {
			continue
		}
		var public bool
		if r.Answers, r.Authorities, public = n.records(q, m); !public {
			return r.fail(dnsmessage.RCodeNameError)
		}
		r.RCode, r.Truncated = m.RCode, m.Truncated
		return r.pack()
	}
	return r.fail(dnsmessage.RCodeServerFailure)
}

// extension is how large a datagram the sender of a message takes, if it says so (EDNS). p is at the
// end of its questions.
func extension(p *dnsmessage.Parser) (int, bool) {
	if p.SkipAllAnswers() != nil || p.SkipAllAuthorities() != nil {
		return 0, false
	}
	for {
		h, err := p.AdditionalHeader()
		if err != nil {
			return 0, false
		}
		if h.Type == dnsmessage.TypeOPT {
			return int(h.Class), true
		}
		if p.SkipAdditional() != nil {
			return 0, false
		}
	}
}

// reply is an answer for the guest.
type reply struct {
	dnsmessage.Header
	Questions   []dnsmessage.Question
	Answers     []dnsmessage.Resource
	Authorities []dnsmessage.Resource
	limit       int  // the most bytes it may have
	extended    bool // the guest speaks EDNS, so its answer does too
}

func (r reply) fail(code dnsmessage.RCode) []byte {
	r.RCode = code
	return r.pack()
}

// pack is the message, or if that's too long one that says so: the guest then asks again over TCP.
func (r reply) pack() []byte {
	m := dnsmessage.Message{Header: r.Header, Questions: r.Questions, Answers: r.Answers, Authorities: r.Authorities}
	if r.extended {
		m.Additionals = []dnsmessage.Resource{edns()}
	}
	raw, err := m.Pack()
	if err == nil && len(raw) > r.limit {
		m.Truncated, m.Answers, m.Authorities = true, nil, nil
		raw, err = m.Pack()
	}
	if err != nil {
		return nil
	}
	return raw
}

// edns says that this end takes datagrams larger than DNS's old limit.
func edns() dnsmessage.Resource {
	return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("."), Type: dnsmessage.TypeOPT, Class: maxDatagram}, Body: &dnsmessage.OPTResource{}}
}

// ask asks one resolver a question, from a port of its own and with an ID of its own.
func (n *Network) ask(q dnsmessage.Question, network string, server netip.AddrPort) (dnsmessage.Message, error) {
	var none dnsmessage.Message
	id := uint16(rand.Uint32()) //nolint:gosec // the lower half
	m := dnsmessage.Message{Header: dnsmessage.Header{ID: id, RecursionDesired: true}, Questions: []dnsmessage.Question{q}, Additionals: []dnsmessage.Resource{edns()}}
	question, err := m.Pack()
	if err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(n.ctx, dnsTimeout)
	defer cancel()
	c, err := n.cfg.Dial(ctx, network, server.String())
	if err != nil {
		return none, err
	}
	defer func() { _ = c.Close() }()
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	if network == "tcp" {
		if err := writeMessage(c, question); err != nil {
			return none, err
		}
		raw, err := readMessage(c)
		if err != nil {
			return none, err
		}
		if m, ok := parse(raw, id, q); ok {
			return m, nil
		}
		return none, errors.New("the resolver answered something else")
	}
	if _, err := c.Write(question); err != nil {
		return none, err
	}
	b := make([]byte, maxMessage)
	for {
		size, err := c.Read(b)
		if err != nil {
			return none, err
		}
		if m, ok := parse(b[:size], id, q); ok { // anything else is stray, or forged
			return m, nil
		}
	}
}

// parse reads a resolver's answer, if it's one to this question.
func parse(raw []byte, id uint16, q dnsmessage.Question) (dnsmessage.Message, bool) {
	var p dnsmessage.Parser
	h, err := p.Start(raw)
	if err != nil || !h.Response || h.ID != id {
		return dnsmessage.Message{}, false
	}
	m := dnsmessage.Message{Header: h}
	if m.Questions, err = p.AllQuestions(); err != nil || len(m.Questions) != 1 {
		return m, false
	}
	if a := m.Questions[0]; a.Type != q.Type || a.Class != q.Class || !strings.EqualFold(a.Name.String(), q.Name.String()) {
		return m, false
	}
	if m.Answers, err = p.AllAnswers(); err == nil {
		m.Authorities, err = p.AllAuthorities()
	}
	if err != nil { // cut short, as a truncated one may be, or broken
		m.Answers, m.Authorities = nil, nil
		return m, h.Truncated
	}
	return m, true
}

// records are what the guest gets to see of an answer: the records of the type it asked for and the
// aliases that lead to them, and for how long there's no such record. It gets none of them, and public is
// false, if one gives an address it may not reach.
func (n *Network) records(q dnsmessage.Question, m dnsmessage.Message) (answers, authorities []dnsmessage.Resource, public bool) {
	for _, r := range m.Answers {
		if r.Header.Class != dnsmessage.ClassINET || r.Header.Type != q.Type && r.Header.Type != dnsmessage.TypeCNAME {
			continue
		}
		if n.givesPrivate(r.Body) {
			return nil, nil, false
		}
		answers = append(answers, r)
	}
	for _, r := range m.Authorities {
		if r.Header.Class == dnsmessage.ClassINET && r.Header.Type == dnsmessage.TypeSOA && len(answers) == 0 {
			authorities = append(authorities, r)
		}
	}
	return answers, authorities, true
}

// givesPrivate reports whether a record has an address the guest may not reach.
func (n *Network) givesPrivate(body dnsmessage.ResourceBody) bool {
	switch b := body.(type) {
	case *dnsmessage.AResource:
		return !n.allowed(netip.AddrFrom4(b.A))
	case *dnsmessage.AAAAResource:
		return !publicIPv6.Contains(netip.AddrFrom16(b.AAAA))
	case *dnsmessage.SVCBResource:
		return n.hintsPrivate(b)
	case *dnsmessage.HTTPSResource:
		return n.hintsPrivate(&b.SVCBResource)
	}
	return false
}

// hintsPrivate is givesPrivate for the addresses a service's record may give along with its name.
func (n *Network) hintsPrivate(b *dnsmessage.SVCBResource) bool {
	four, _ := b.GetParam(dnsmessage.SVCParamIPv4Hint)
	six, _ := b.GetParam(dnsmessage.SVCParamIPv6Hint)
	if len(four)%4 != 0 || len(six)%16 != 0 {
		return true // not addresses
	}
	for a := range slices.Chunk(four, 4) {
		if !n.allowed(netip.AddrFrom4([4]byte(a))) {
			return true
		}
	}
	for a := range slices.Chunk(six, 16) {
		if !publicIPv6.Contains(netip.AddrFrom16([16]byte(a))) {
			return true
		}
	}
	return false
}

// isPrivate reports whether a question is about the networks here: a name that only means something
// on them, an address for a name without a dot, or the name of a private address or one on a network
// this machine is on.
func (n *Network) isPrivate(q dnsmessage.Question) bool {
	name := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
	if slices.ContainsFunc(nearby, func(zone string) bool { return name == zone || strings.HasSuffix(name, "."+zone) }) {
		return true
	}
	if q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeAAAA {
		return !strings.Contains(name, ".")
	}
	if host, ok := strings.CutSuffix(name, ".in-addr.arpa"); ok {
		return !n.publicReverse(host)
	}
	return strings.HasSuffix(name, ".ip6.arpa") && !strings.HasSuffix(name, ".2.ip6.arpa") && !strings.HasSuffix(name, ".3.ip6.arpa") // public IPv6 is 2000::/3
}

// publicReverse reports whether the address, or the start of one, that a reverse name spells
// backwards is public.
func (n *Network) publicReverse(host string) bool {
	parts := strings.Split(host, ".")
	slices.Reverse(parts)
	if len(parts) > 4 {
		return false
	}
	var a [4]byte
	for i, part := range parts {
		b, err := strconv.ParseUint(part, 10, 8)
		if err != nil {
			return false
		}
		a[i] = byte(b)
	}
	near, err := n.networks()
	if err != nil {
		return false
	}
	zone := netip.PrefixFrom(netip.AddrFrom4(a), 8*len(parts))
	return !slices.ContainsFunc(append(slices.Clone(vmguest.Blocked), near...), zone.Overlaps)
}

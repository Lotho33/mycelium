package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// TestCFResolverDialHonorsNetwork asks the Dial init() installs for a TCP and
// for a UDP dial. The Go resolver retries a truncated UDP answer over TCP
// (net/dnsclient_unix.go: exchange), so a Dial that hands back a *net.UDPConn
// for network="tcp" silently disables that retry and the truncated answer is
// returned as if it were complete.
//
// Both dials go to listeners on 127.0.0.1: the check must not need the
// internet, and a machine without a route to the public resolvers must not
// turn it into a silent skip.
func TestCFResolverDialHonorsNetwork(t *testing.T) {
	if r := net.DefaultResolver; r == nil || r.Dial == nil {
		t.Fatal("net.DefaultResolver has no custom Dial: init() did not install one")
	}

	tcpL, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { tcpL.Close() })
	go func() {
		for {
			c, err := tcpL.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	udpPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	t.Cleanup(func() { udpPC.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			if _, _, err := udpPC.ReadFrom(buf); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := newCFResolver([]string{tcpL.Addr().String()}).Dial(ctx, "tcp", tcpL.Addr().String())
	if err != nil {
		t.Fatalf(`Dial(network="tcp"): %v`, err)
	}
	defer conn.Close()
	if _, isUDP := conn.(*net.UDPConn); isUDP {
		t.Fatal(`Dial(network="tcp") returned a *net.UDPConn: the TCP retry on a truncated UDP answer can never run`)
	}
	if _, isTCP := conn.(*net.TCPConn); !isTCP {
		t.Fatalf(`Dial(network="tcp") returned %T, want *net.TCPConn`, conn)
	}

	// The UDP path must stay UDP: the fix only maps "udp" to udp4.
	udpAddr := udpPC.LocalAddr().String()
	udpConn, err := newCFResolver([]string{udpAddr}).Dial(ctx, "udp", udpAddr)
	if err != nil {
		t.Fatalf(`Dial(network="udp"): %v`, err)
	}
	defer udpConn.Close()
	if _, isUDP := udpConn.(*net.UDPConn); !isUDP {
		t.Fatalf(`Dial(network="udp") returned %T, want *net.UDPConn`, udpConn)
	}
}

// The end-to-end half: a UDP answer over 512 bytes with TC=1 must be retried
// over TCP. Both resolvers below dial the same two local servers, the only
// difference being whether the Dial honours its network argument (the shape
// init() had before the fix, versus the shape it has now).

const dnsFixTestHost = "truncated-retry-fix.example.test"

// dnsSplitQuery splits a DNS query into its id, the wire form of the question
// section (echoed back verbatim in the reply) and the query type.
func dnsSplitQuery(msg []byte) (id uint16, question []byte, qtype uint16, err error) {
	if len(msg) < 12 {
		return 0, nil, 0, errors.New("dns: message shorter than the header")
	}
	i := 12
	for {
		if i >= len(msg) {
			return 0, nil, 0, errors.New("dns: unterminated question name")
		}
		l := int(msg[i])
		if l&0xC0 != 0 {
			return 0, nil, 0, errors.New("dns: compressed name in a query")
		}
		i++
		if l == 0 {
			break
		}
		i += l
	}
	if i+4 > len(msg) {
		return 0, nil, 0, errors.New("dns: truncated question type/class")
	}
	qtype = binary.BigEndian.Uint16(msg[i : i+2])
	return binary.BigEndian.Uint16(msg[:2]), msg[12 : i+4], qtype, nil
}

// dnsHeader is a DNS header with one question and n answers.
func dnsHeader(id uint16, flags uint16, answers uint16) []byte {
	h := make([]byte, 12)
	h[0], h[1] = byte(id>>8), byte(id)
	h[2], h[3] = byte(flags>>8), byte(flags)
	h[4], h[5] = 0, 1 // QDCOUNT
	h[6], h[7] = byte(answers>>8), byte(answers)
	return h
}

// startTruncatedUDPDNS answers every query with TC=1 and no records, the way a
// resolver does when the answer doesn't fit in the UDP datagram (RFC 5966: the
// client must retry over TCP).
func startTruncatedUDPDNS(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			id, question, _, err := dnsSplitQuery(buf[:n])
			if err != nil {
				continue
			}
			resp := append(dnsHeader(id, 0x8200, 0), question...) // QR=1, TC=1
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	t.Cleanup(func() { pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr).String()
}

// startFullTCPDNS answers the same queries over TCP with the real records.
func startFullTCPDNS(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				var lenBuf [2]byte
				if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
					return
				}
				msg := make([]byte, int(binary.BigEndian.Uint16(lenBuf[:])))
				if _, err := io.ReadFull(c, msg); err != nil {
					return
				}
				id, question, qtype, err := dnsSplitQuery(msg)
				if err != nil {
					return
				}
				resp := dnsTCPResponse(id, question, qtype)
				lenBuf[0], lenBuf[1] = byte(len(resp)>>8), byte(len(resp))
				_, _ = c.Write(append(lenBuf[:], resp...))
			}()
		}
	}()
	t.Cleanup(func() { l.Close() })
	return l.Addr().(*net.TCPAddr).String()
}

// dnsTCPResponse is a non-truncated answer with one record for the queried type.
func dnsTCPResponse(id uint16, question []byte, qtype uint16) []byte {
	var rdata []byte
	switch qtype {
	case 1: // A
		rdata = net.IPv4(93, 184, 216, 34).To4()
	case 28: // AAAA
		rdata = []byte(net.IPv6loopback)
	default:
		return append(dnsHeader(id, 0x8000, 0), question...)
	}
	resp := append(dnsHeader(id, 0x8000, 1), question...)
	resp = append(resp, 0xC0, 0x0C)                        // name pointer to the question
	resp = append(resp, byte(qtype>>8), byte(qtype), 0, 1) // type, class IN
	resp = append(resp, 0, 0, 1, 44)                       // TTL
	resp = append(resp, byte(len(rdata)>>8), byte(len(rdata)))
	resp = append(resp, rdata...)
	return resp
}

// dnsTestResolver dials the two local servers, alternating between them per
// dial like init() does. honorNetwork=false reproduces the pre-fix Dial, which
// drops the network argument and always dials UDP.
func dnsTestResolver(udpAddr, tcpAddr string, honorNetwork bool) *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			if !honorNetwork || network == "udp" {
				return d.DialContext(ctx, "udp4", udpAddr)
			}
			return d.DialContext(ctx, "tcp4", tcpAddr)
		},
	}
}

func TestTruncatedAnswerRetriesOverTCP(t *testing.T) {
	udpAddr := startTruncatedUDPDNS(t)
	tcpAddr := startFullTCPDNS(t)

	fixed, err := dnsTestResolver(udpAddr, tcpAddr, true).LookupIPAddr(context.Background(), dnsFixTestHost)
	if err != nil {
		t.Fatalf("a Dial that honours network must retry over TCP: %v", err)
	}
	if !slicesContainIP(fixed, "93.184.216.34") {
		t.Fatalf("want 93.184.216.34 among %v", fixed)
	}

	// The pre-fix shape: the second attempt gets a *net.UDPConn again, the
	// truncated answer is returned as complete and the lookup fails for good.
	broken, err := dnsTestResolver(udpAddr, tcpAddr, false).LookupIPAddr(context.Background(), dnsFixTestHost)
	if err == nil {
		t.Fatalf("a Dial that drops network must fail on a truncated answer, got %v", broken)
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !strings.Contains(dnsErr.Err, "lame referral") {
		t.Fatalf("want a lame referral from the missing TCP retry, got %v", err)
	}
}

func slicesContainIP(ips []net.IPAddr, want string) bool {
	for _, a := range ips {
		if a.IP.String() == want {
			return true
		}
	}
	return false
}

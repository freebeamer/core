package enet

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/freebeamer/core/pkg/doip"
	"github.com/freebeamer/core/pkg/hsfz"
)

// HSFZ vehicle identification: a frame with this control word and an
// empty payload, sent over UDP to port 6811, asks BMW gateways to reply
// with "DIAGADR<n>BMWMAC<12 hex>BMWVIN<17 chars>".
const hsfzControlVehicleIdent hsfz.ControlWord = 0x0011

// DoIP vehicle identification request (payload type 0x0001, empty) and
// vehicle announcement / identification response (0x0004) on UDP 13400.
// ISO 13400-2 lets the request carry protocol version 0xFF ("default"),
// which every DoIP entity must accept.
const (
	doipPayloadVehicleIdentRequest doip.PayloadType = 0x0001
	doipPayloadVehicleAnnouncement doip.PayloadType = 0x0004
	doipProtocolVersionDefault     byte             = 0xFF
)

// Announcement is one gateway that answered UDP vehicle identification.
type Announcement struct {
	// Address the reply came from: the host to dial.
	Address  string
	Protocol Protocol
	VIN      string
	// DiagAddress is the HSFZ DIAGADR or DoIP logical address, if given.
	DiagAddress *uint16
	MAC         string
}

func (a Announcement) String() string {
	s := fmt.Sprintf("%s at %s", a.Protocol, a.Address)
	if a.VIN != "" {
		s += ", VIN " + a.VIN
	}
	if a.DiagAddress != nil {
		s += fmt.Sprintf(", address 0x%X", *a.DiagAddress)
	}
	if a.MAC != "" {
		s += ", MAC " + a.MAC
	}
	return s
}

var (
	hsfzDiagAddr = regexp.MustCompile(`DIAGADR(\d+)`)
	hsfzVIN      = regexp.MustCompile(`BMWVIN([A-Z0-9]{17})`)
	hsfzMAC      = regexp.MustCompile(`BMWMAC([0-9A-Fa-f]{12})`)
)

// ParseAnnouncement decodes one UDP datagram as an HSFZ vehicle
// identification reply or a DoIP vehicle announcement. It reports false
// for anything else, including our own requests echoed by a broadcast.
func ParseAnnouncement(address string, data []byte) (Announcement, bool) {
	if len(data) > 6 {
		length := binary.BigEndian.Uint32(data[0:4])
		control := hsfz.ControlWord(binary.BigEndian.Uint16(data[4:6]))
		if control == hsfzControlVehicleIdent && int(length) == len(data)-6 {
			text := string(data[6:])
			a := Announcement{Address: address, Protocol: HSFZ}
			if m := hsfzDiagAddr.FindStringSubmatch(text); m != nil {
				if n, err := strconv.ParseUint(m[1], 10, 16); err == nil {
					v := uint16(n)
					a.DiagAddress = &v
				}
			}
			if m := hsfzVIN.FindStringSubmatch(text); m != nil {
				a.VIN = m[1]
			}
			if m := hsfzMAC.FindStringSubmatch(text); m != nil {
				a.MAC = m[1]
			}
			return a, true
		}
	}
	if len(data) >= 8 && data[1] == 0xFF^data[0] {
		payloadType := doip.PayloadType(binary.BigEndian.Uint16(data[2:4]))
		length := binary.BigEndian.Uint32(data[4:8])
		payload := data[8:]
		if payloadType == doipPayloadVehicleAnnouncement && len(payload) >= 19 && int(length) == len(payload) {
			logical := binary.BigEndian.Uint16(payload[17:19])
			return Announcement{
				Address:     address,
				Protocol:    DoIP,
				VIN:         strings.TrimSpace(strings.Trim(string(payload[:17]), "\x00")),
				DiagAddress: &logical,
			}, true
		}
	}
	return Announcement{}, false
}

// DiscoverOptions tunes Discover. Zero values select the defaults noted.
type DiscoverOptions struct {
	// HSFZPort is the UDP port for HSFZ identification. Default 6811.
	HSFZPort int
	// DoIPPort is the UDP port for DoIP identification. Default 13400.
	DoIPPort int
	// NoBroadcast asks only host, not the whole local network.
	NoBroadcast bool
	// Wait is how long replies are collected. Default 1.5s.
	Wait time.Duration
	Log  func(string)
}

// Discover asks host (and, unless NoBroadcast, every device on the
// local network) to identify itself over UDP, as HSFZ and as DoIP, and
// returns the replies collected within Wait. It never fails: no answer
// is an empty slice.
//
// The replies name a gateway's address and protocol but not a custom
// TCP port; a WiFi adapter may also not pass UDP through at all.
func Discover(ctx context.Context, host string, opts DiscoverOptions) []Announcement {
	if opts.HSFZPort == 0 {
		opts.HSFZPort = hsfz.ControlPort
	}
	if opts.DoIPPort == 0 {
		opts.DoIPPort = doip.DefaultTCPPort
	}
	if opts.Wait == 0 {
		opts.Wait = 1500 * time.Millisecond
	}
	if opts.Log == nil {
		opts.Log = func(string) {}
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		opts.Log("discovery failed: " + err.Error())
		return nil
	}
	defer conn.Close()

	hsfzRequest := hsfz.PackFrame(hsfzControlVehicleIdent, nil)
	doipRequest := []byte{doipProtocolVersionDefault, 0xFF ^ doipProtocolVersionDefault, 0, byte(doipPayloadVehicleIdentRequest), 0, 0, 0, 0}
	var targets []net.IP
	if ip := net.ParseIP(host); ip != nil {
		targets = append(targets, ip)
	} else if addrs, err := net.DefaultResolver.LookupIP(ctx, "ip4", host); err == nil {
		targets = append(targets, addrs...)
	}
	if !opts.NoBroadcast {
		targets = append(targets, net.IPv4bcast)
	}
	for _, ip := range targets {
		for _, req := range []struct {
			data []byte
			port int
		}{{hsfzRequest, opts.HSFZPort}, {doipRequest, opts.DoIPPort}} {
			if _, err := conn.WriteToUDP(req.data, &net.UDPAddr{IP: ip, Port: req.port}); err != nil {
				opts.Log(fmt.Sprintf("discovery send to %s:%d failed: %v", ip, req.port, err))
			}
		}
	}

	deadline := time.Now().Add(opts.Wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn.SetReadDeadline(deadline)
	seen := map[string]bool{}
	var found []Announcement
	buf := make([]byte, 2048)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			break // deadline reached (or socket closed)
		}
		a, ok := ParseAnnouncement(from.IP.String(), buf[:n])
		if !ok {
			continue
		}
		key := a.Address + "/" + string(a.Protocol)
		if seen[key] {
			continue
		}
		seen[key] = true
		found = append(found, a)
		opts.Log("discovery reply: " + a.String())
	}
	return found
}

// DefaultReachabilityPorts are dialled at once to tell whether a host is
// on the network at all.
var DefaultReachabilityPorts = []int{80, 443, 22, 23, 53, 8080, 35000, hsfz.DefaultTCPPort, doip.DefaultTCPPort, hsfz.ControlPort}

// Reachable reports whether anything at host answers on TCP: a port that
// accepts or actively refuses (RST) proves the host is there. Timeouts
// and "network unreachable" on every port mean it isn't, and a full port
// sweep would only wait out each timeout in turn.
func Reachable(ctx context.Context, host string, ports []int, timeout time.Duration) bool {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dialer := net.Dialer{Timeout: timeout}
	results := make(chan bool, len(ports))
	for _, port := range ports {
		go func(port int) {
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
			if err == nil {
				conn.Close()
			}
			results <- err == nil || isRefused(err)
		}(port)
	}
	for range ports {
		if <-results {
			return true
		}
	}
	return false
}

// isDialError reports that a TCP connection could not be made at all, so
// trying the other protocol on the same port is pointless.
func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// Endpoint is a host, port and protocol that worked.
type Endpoint struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Protocol Protocol `json:"protocol"`
}

func (e Endpoint) String() string {
	return fmt.Sprintf("%s on %s", e.Protocol, net.JoinHostPort(e.Host, strconv.Itoa(e.Port)))
}

// EndpointMemory remembers, per configured adapter address, the
// endpoint that last answered, so an adapter on a custom port is only
// searched for once. Implementations must not fail Connect: storage
// errors are theirs to swallow or log.
type EndpointMemory interface {
	Recall(adapter string) (Endpoint, bool)
	Remember(adapter string, endpoint Endpoint)
}

// MapMemory is an in-process EndpointMemory.
type MapMemory struct {
	mu      sync.Mutex
	entries map[string]Endpoint
}

func (m *MapMemory) Recall(adapter string) (Endpoint, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[adapter]
	return e, ok
}

func (m *MapMemory) Remember(adapter string, endpoint Endpoint) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[string]Endpoint{}
	}
	m.entries[adapter] = endpoint
}

// FileMemory stores endpoints as a JSON object in Path. Read and write
// errors are ignored: memory is an optimisation, never a reason a
// connection fails.
type FileMemory struct {
	Path string
	mu   sync.Mutex
}

func (f *FileMemory) read() map[string]Endpoint {
	entries := map[string]Endpoint{}
	if data, err := os.ReadFile(f.Path); err == nil {
		_ = json.Unmarshal(data, &entries)
	}
	return entries
}

func (f *FileMemory) Recall(adapter string) (Endpoint, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.read()[adapter]
	if ok && (e.Host == "" || e.Port <= 0 || (e.Protocol != HSFZ && e.Protocol != DoIP)) {
		return Endpoint{}, false
	}
	return e, ok
}

func (f *FileMemory) Remember(adapter string, endpoint Endpoint) {
	f.mu.Lock()
	defer f.mu.Unlock()
	entries := f.read()
	entries[adapter] = endpoint
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(f.Path, data, 0o600)
}

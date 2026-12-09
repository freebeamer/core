package enet

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/freebeamer/core/pkg/doip"
	"github.com/freebeamer/core/pkg/hsfz"
)

// udpResponder answers every datagram on a localhost UDP port with reply.
func udpResponder(t *testing.T, reply []byte) int {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			_, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			conn.WriteToUDP(reply, from)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr).Port
}

func hsfzIdentReply(text string) []byte {
	return hsfz.PackFrame(hsfzControlVehicleIdent, []byte(text))
}

func doipAnnouncement(vin string, logical uint16) []byte {
	payload := append([]byte(vin), byte(logical>>8), byte(logical))
	payload = append(payload, make([]byte, 13)...) // EID, GID, further action
	msg := []byte{doip.ProtocolVersion2012, 0xFF ^ doip.ProtocolVersion2012, 0, byte(doipPayloadVehicleAnnouncement), 0, 0, 0, 0}
	binary.BigEndian.PutUint32(msg[4:8], uint32(len(payload)))
	return append(msg, payload...)
}

// discoveryOptions points discovery at localhost responders only.
func discoveryOptions(port, hsfzUDP, doipUDP int) Options {
	opts := fastOptions(port, []int{}...)
	opts.NoDiscover = false
	opts.Discover = DiscoverOptions{HSFZPort: hsfzUDP, DoIPPort: doipUDP, NoBroadcast: true, Wait: 300 * time.Millisecond}
	return opts
}

func TestParseHSFZAnnouncement(t *testing.T) {
	a, ok := ParseAnnouncement("192.168.4.1", hsfzIdentReply("DIAGADR10BMWMAC001A37ABCDEFBMWVINWBAFR1C50BC123456"))
	if !ok || a.Protocol != HSFZ || a.VIN != "WBAFR1C50BC123456" || a.MAC != "001A37ABCDEF" || a.DiagAddress == nil || *a.DiagAddress != 10 {
		t.Fatalf("announcement = %+v, %v", a, ok)
	}
}

func TestOwnRequestsAreNotAnnouncements(t *testing.T) {
	if _, ok := ParseAnnouncement("x", hsfz.PackFrame(hsfzControlVehicleIdent, nil)); ok {
		t.Error("empty HSFZ identification request parsed as a reply")
	}
	req := []byte{doipProtocolVersionDefault, 0xFF ^ doipProtocolVersionDefault, 0, byte(doipPayloadVehicleIdentRequest), 0, 0, 0, 0}
	if _, ok := ParseAnnouncement("x", req); ok {
		t.Error("DoIP identification request parsed as a reply")
	}
}

func TestConnectViaHSFZDiscovery(t *testing.T) {
	gateway := listen(t, hsfzECU(true))
	udp := udpResponder(t, hsfzIdentReply("DIAGADR10BMWVINWBAFR1C50BC123456"))
	opts := discoveryOptions(closedPort(t), udp, closedPort(t))
	opts.HSFZPort = gateway
	link, err := Connect(context.Background(), "127.0.0.1", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	if link.Protocol != HSFZ || link.Port != gateway || len(link.Discovered) != 1 || link.Discovered[0].VIN != "WBAFR1C50BC123456" {
		t.Fatalf("link = %+v", link)
	}
}

func TestConnectViaDoIPDiscovery(t *testing.T) {
	entity := listen(t, doipEntity)
	udp := udpResponder(t, doipAnnouncement("WBA5A31000G123456", 0x10))
	opts := discoveryOptions(closedPort(t), closedPort(t), udp)
	opts.DoIPPort = entity
	link, err := Connect(context.Background(), "127.0.0.1", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	if link.Protocol != DoIP || link.Port != entity || *link.Discovered[0].DiagAddress != 0x10 {
		t.Fatalf("link = %+v", link)
	}
}

func TestConnectUsesRememberedEndpointBeforeSweep(t *testing.T) {
	gateway := listen(t, hsfzECU(true))
	memory := &MapMemory{}
	memory.Remember("127.0.0.1", Endpoint{Host: "127.0.0.1", Port: gateway, Protocol: HSFZ})
	var log []string
	opts := fastOptions(closedPort(t), []int{}...)
	opts.Memory = memory
	opts.Log = func(s string) { log = append(log, s) }
	link, err := Connect(context.Background(), "127.0.0.1", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	joined := strings.Join(log, "\n")
	if link.Port != gateway || !strings.Contains(joined, "remembered endpoint") || strings.Contains(joined, "sweeping") {
		t.Fatalf("link = %+v\nlog:\n%s", link, joined)
	}
}

func TestConnectRemembersWhatAnswered(t *testing.T) {
	gateway := listen(t, hsfzECU(true))
	memory := &FileMemory{Path: filepath.Join(t.TempDir(), "sub", "enet-endpoints.json")}
	opts := fastOptions(closedPort(t), gateway)
	opts.Memory = memory
	link, err := Connect(context.Background(), "127.0.0.1", opts)
	if err != nil {
		t.Fatal(err)
	}
	link.Close()
	again := &FileMemory{Path: memory.Path}
	if e, ok := again.Recall("127.0.0.1"); !ok || e != (Endpoint{Host: "127.0.0.1", Port: gateway, Protocol: HSFZ}) {
		t.Fatalf("recalled %+v, %v", e, ok)
	}
}

func TestConnectUnreachableFailsBeforeSweep(t *testing.T) {
	var log []string
	opts := Options{
		DialTimeout:         300 * time.Millisecond,
		ProbeTimeout:        300 * time.Millisecond,
		SweepPorts:          []int{1, 2, 3},
		Discover:            DiscoverOptions{NoBroadcast: true, Wait: 200 * time.Millisecond},
		ReachabilityTimeout: 300 * time.Millisecond,
		Log:                 func(s string) { log = append(log, s) },
	}
	start := time.Now()
	// TEST-NET-1 (192.0.2.0/24) is never routed: every dial times out or
	// is unreachable.
	_, err := Connect(context.Background(), "192.0.2.1", opts)
	joined := strings.Join(log, "\n")
	if !errors.Is(err, ErrUnreachable) || strings.Contains(joined, "sweeping") {
		t.Fatalf("err = %v\nlog:\n%s", err, joined)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("took %v", elapsed)
	}
}

func TestRefusedDialCountsAsReachable(t *testing.T) {
	var log []string
	opts := fastOptions(closedPort(t), closedPort(t))
	opts.Log = func(s string) { log = append(log, s) }
	_, err := Connect(context.Background(), "127.0.0.1", opts)
	joined := strings.Join(log, "\n")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(joined, "sweeping") || strings.Contains(joined, "is reachable") {
		t.Fatalf("err = %v\nlog:\n%s", err, joined)
	}
}

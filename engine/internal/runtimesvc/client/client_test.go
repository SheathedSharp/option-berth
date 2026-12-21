package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

// Only the major protocol version has to match: additive changes bump the
// minor, so a client accepts any runtime service on its own major.
func TestCheckProtocolMajorOnly(t *testing.T) {
	major, err := strconv.Atoi(strings.Split(rpc.ProtocolVersion, ".")[0])
	if err != nil {
		t.Fatal(err)
	}
	atMinor := func(suffix string) string { return fmt.Sprintf("%d%s", major, suffix) }

	accepted := []string{
		rpc.ProtocolVersion,
		atMinor(".0.0"),
		atMinor(".4.0"),
		atMinor(".0.99"),
		"v" + atMinor(".2.3"),
		" " + atMinor(".2.3") + " ",
	}
	for _, runtimeService := range accepted {
		if err := CheckProtocol(runtimeService); err != nil {
			t.Errorf("CheckProtocol(%q) = %v, want nil", runtimeService, err)
		}
	}

	refused := []string{
		fmt.Sprintf("%d.0.0", major+1),
		fmt.Sprintf("%d.9.0", major+2),
	}
	for _, runtimeService := range refused {
		err := CheckProtocol(runtimeService)
		var mismatch *ProtocolMismatchError
		if !errors.As(err, &mismatch) {
			t.Errorf("CheckProtocol(%q) = %v, want a ProtocolMismatchError", runtimeService, err)
			continue
		}
		if !strings.Contains(mismatch.Error(), "oberth runtime service restart") {
			t.Errorf("mismatch message has no restart hint: %q", mismatch.Error())
		}
	}
}

func TestCheckProtocolRejectsUnparseableVersions(t *testing.T) {
	for _, version := range []string{"", "   ", "one.two.three", "x"} {
		if err := CheckProtocol(version); err == nil {
			t.Errorf("CheckProtocol(%q) accepted a bad version", version)
		}
	}
}

func TestSubscribeInclude(t *testing.T) {
	cases := []struct {
		options SubscribeOptions
		want    string
	}{
		// Nothing requested.
		{SubscribeOptions{}, ""},
		// Each kind on its own.
		{SubscribeOptions{Stats: true}, "stats"},
		{SubscribeOptions{Health: true}, "health"},
		// Both, in the order the wire expects.
		{SubscribeOptions{Stats: true, Health: true}, "stats,health"},
	}
	for _, tc := range cases {
		if got := strings.Join(tc.options.include(), ","); got != tc.want {
			t.Errorf("include() for %+v = %q, want %q", tc.options, got, tc.want)
		}
	}
}

func TestShutdownIgnoringProtocolStopsV3HostAndRejectsV2(t *testing.T) {
	runFakeHost := func(t *testing.T, proto string) (string, <-chan bool) {
		t.Helper()
		dir, err := os.MkdirTemp("", "ob-rs-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sock := filepath.Join(dir, "rs.sock")
		ln, err := runtimesvc.Listen(sock)
		if err != nil {
			t.Fatalf("runtimesvc.Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		gotShutdown := make(chan bool, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			dec, enc := rpc.NewDecoder(conn, 1<<20), rpc.NewEncoder(conn)
			for {
				msg, err := dec.Next()
				if err != nil {
					return
				}
				switch msg.Method {
				case "runtime.service.hello":
					res, _ := json.Marshal(rpc.RuntimeServiceHelloResult{
						RuntimeServiceVersion: "v3.7.0",
						ProtocolVersion:       proto,
						PID:                   4242,
					})
					_ = enc.Encode(rpc.Message{JSONRPC: rpc.Version, ID: msg.ID, Result: res})
				case "runtime.service.shutdown":
					res, _ := json.Marshal(rpc.OKResult{OK: true})
					_ = enc.Encode(rpc.Message{JSONRPC: rpc.Version, ID: msg.ID, Result: res})
					gotShutdown <- true
					// Keep the peer open until the client finishes reading the
					// reply and closes its side, avoiding a Linux socket EOF race.
					_, _ = dec.Next()
					return
				}
			}
		}()
		return sock, gotShutdown
	}

	sockV3, shutV3 := runFakeHost(t, "3.1.0")
	// Verify Dial surfaces ProtocolMismatchError with PID & version, then ShutdownIgnoringProtocol succeeds.
	if _, err := Dial(context.Background(), ClientInfo{Name: "cli", Socket: sockV3}); err == nil {
		t.Fatal("Dial accepted v3.1.0 host")
	} else {
		var mismatch *ProtocolMismatchError
		if !errors.As(err, &mismatch) || mismatch.PID != 4242 || mismatch.RuntimeServiceVersion != "v3.7.0" {
			t.Fatalf("mismatch = %#v (err=%v)", mismatch, err)
		}
	}
	sockV3b, shutV3b := runFakeHost(t, "3.1.0")
	if err := ShutdownIgnoringProtocol(context.Background(), ClientInfo{Name: "cli", Socket: sockV3b}); err != nil {
		t.Fatalf("ShutdownIgnoringProtocol(v3.1.0): %v", err)
	}
	if !<-shutV3b {
		t.Fatal("v3.1.0 host did not receive shutdown")
	}
	_ = shutV3

	sockV2, _ := runFakeHost(t, "2.0.0")
	if err := ShutdownIgnoringProtocol(context.Background(), ClientInfo{Name: "cli", Socket: sockV2}); err == nil {
		t.Fatal("ShutdownIgnoringProtocol must refuse pre-protocol-3 hosts")
	}
}

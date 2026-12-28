package docker

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseEngineEventDecodesComposeLifecycleEvent(t *testing.T) {
	raw := []byte(`{"Action":"die","id":"abc12345","timeNano":1700000000,"Actor":{"ID":"abc12345","Attributes":{"name":"berth-wt1-api-1","image":"myapp:latest","com.docker.compose.service":"api","com.docker.compose.project":"berth-wt1","com.docker.compose.project.working_dir":"/tmp/work/app","exitCode":"137"}}}`)
	ev, ok := ParseEngineEvent(raw)
	if !ok {
		t.Fatal("ParseEngineEvent returned ok=false")
	}
	if ev.Action != "die" || ev.ContainerName != "berth-wt1-api-1" || ev.ComposeService != "api" || ev.ComposeProject != "berth-wt1" || ev.ExitCode != "137" || ev.WorkingDir != "/tmp/work/app" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if _, ok := ParseEngineEvent([]byte(`not json`)); ok {
		t.Fatal("invalid JSON must return ok=false")
	}
}

func TestComposeFilesIncludesSiblingOverrideAutomatically(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "docker-compose.yml")
	override := filepath.Join(dir, "docker-compose.override.yml")
	if err := os.WriteFile(base, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := ComposeFiles(dir, "docker-compose.yml")
	if !reflect.DeepEqual(got, []string{base}) {
		t.Fatalf("without override = %v, want [%s]", got, base)
	}
	if err := os.WriteFile(override, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = ComposeFiles(dir, "docker-compose.yml")
	if !reflect.DeepEqual(got, []string{base, override}) {
		t.Fatalf("with override = %v, want [%s %s]", got, base, override)
	}
}

func TestParseNetworkSubnetsOutputExcludesOwnBerthPrefix(t *testing.T) {
	raw := []byte(
		"bridge\t172.17.0.0/16 \n" +
			"oe-sinamics-ztnet_app-network\t172.31.255.0/29 \n" +
			"berth-wt_abc_app-network\t10.200.0.0/29 \n",
	)
	got := parseNetworkSubnetsOutput(raw, "berth-wt_abc_")
	want := []string{"172.17.0.0/16", "172.31.255.0/29"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseNetworkSubnetsOutput = %v, want %v", got, want)
	}
}

func TestParsePortsPreservesUDPProtocolOnObservedContainer(t *testing.T) {
	listed := parsePS([]byte("ztnet-zerotier\tzyclonite/zerotier:1.14.2\t0.0.0.0:9993->9993/udp, 0.0.0.0:3000->3000/tcp\tzerotier\tproj\t/tmp/repo\trunning\tUp 5s\n"))
	obs := toObservedContainers(listed)
	if len(obs) != 1 {
		t.Fatalf("expected 1 container, got %d", len(obs))
	}
	if !reflect.DeepEqual(obs[0].Ports, []int{9993, 3000}) {
		t.Fatalf("Ports = %v, want [9993 3000]", obs[0].Ports)
	}
	if !reflect.DeepEqual(obs[0].UDPPorts, []int{9993}) {
		t.Fatalf("UDPPorts = %v, want [9993]", obs[0].UDPPorts)
	}
}

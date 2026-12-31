package docker

import (
	"slices"
	"testing"
)

func TestToObservedContainersParsesPortsAndLabels(t *testing.T) {
	raw := []byte(
		"app_web\tnginx:1.27\t0.0.0.0:8080->80/tcp, [::]:8080->80/tcp, 127.0.0.1:8443->443/tcp\tweb\toe-demo\t/tmp/repo\trunning\tUp 5 minutes\n" +
			"app_api\tztnet:latest\t\tztnet\toe-demo\t/tmp/repo\texited\tExited (137) 10 seconds ago\n",
	)
	got := toObservedContainers(parsePS(raw))
	if len(got) != 2 {
		t.Fatalf("got %d containers, want 2", len(got))
	}
	c := got[0]
	if c.Name != "app_web" || c.ComposeService != "web" || c.ComposeProject != "oe-demo" || c.ComposeWorkingDir != "/tmp/repo" || c.State != "running" || c.Status != "Up 5 minutes" {
		t.Fatalf("unexpected running container: %+v", c)
	}
	if len(c.Ports) != 2 || c.Ports[0] != 8080 || c.Ports[1] != 8443 {
		t.Fatalf("deduplicated ports = %v, want [8080 8443]", c.Ports)
	}
	exited := got[1]
	if exited.Name != "app_api" || exited.State != "exited" || exited.Status != "Exited (137) 10 seconds ago" || exited.ComposeService != "ztnet" {
		t.Fatalf("unexpected exited container: %+v", exited)
	}
}

func TestObservedIPv6OnlyPublications(t *testing.T) {
	raw := []byte("app\timage\t[::]:8080->80/tcp, :::8443->443/tcp, [::1]:5353->53/udp, 2001:db8::2:8080->80/tcp\tweb\tproject\t/repo\n")
	got := toObservedContainers(parsePS(raw))
	if len(got) != 1 || !slices.Equal(got[0].Ports, []int{8080, 8443, 5353}) {
		t.Fatalf("IPv6 publications: %+v", got)
	}
}

func TestInvalidPublishedEndpoints(t *testing.T) {
	for _, entry := range []string{"::->80/tcp", "[::1:8080->80/tcp", "127.0.0.1:0->80/tcp", "127.0.0.1:65536->80/tcp", "[::]:8080->0/tcp", "[::]:8080->-1/tcp", "[::]:8080->65536/tcp", "bad:8080->80/tcp"} {
		if _, ok := parsePortEntry(entry); ok {
			t.Errorf("accepted %q", entry)
		}
	}
}

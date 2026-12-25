package docker

import "testing"

func TestToObservedContainersParsesPortsAndLabels(t *testing.T) {
	raw := []byte("app_web\tnginx:1.27\t0.0.0.0:8080->80/tcp, [::]:8080->80/tcp, 127.0.0.1:8443->443/tcp\tweb\toe-demo\t/tmp/repo\n")
	got := toObservedContainers(parsePS(raw))
	if len(got) != 1 {
		t.Fatalf("got %d containers, want 1", len(got))
	}
	c := got[0]
	if c.Name != "app_web" || c.ComposeService != "web" || c.ComposeProject != "oe-demo" || c.ComposeWorkingDir != "/tmp/repo" {
		t.Fatalf("unexpected container: %+v", c)
	}
	if len(c.Ports) != 2 || c.Ports[0] != 8080 || c.Ports[1] != 8443 {
		t.Fatalf("deduplicated ports = %v, want [8080 8443]", c.Ports)
	}
}

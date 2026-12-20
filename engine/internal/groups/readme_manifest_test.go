package groups

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var readmeYAMLBlockRe = regexp.MustCompile("(?s)```yaml\\r?\\n(.*?)\\r?\\n```")

// TestReadmeManifestExamplesParse verifies that every YAML manifest example in
// the bilingual READMEs parses cleanly through the real manifest parser.
func TestReadmeManifestExamplesParse(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	for _, name := range []string{"README.md", "README.zh.md"} {
		path := filepath.Join(root, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		matches := readmeYAMLBlockRe.FindAllSubmatch(raw, -1)
		if len(matches) == 0 {
			t.Fatalf("%s has no ```yaml example block", name)
		}
		for i, match := range matches {
			cfg, err := Parse("oberth.yaml", match[1])
			if err != nil {
				t.Fatalf("%s yaml block #%d failed groups.Parse: %v\n%s", name, i+1, err, string(match[1]))
			}
			if len(cfg.Services) == 0 {
				t.Fatalf("%s yaml block #%d parsed 0 services", name, i+1)
			}
		}
	}
}

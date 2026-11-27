package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every environment variable the code reads must be in the configuration reference.
func TestConfigurationReferenceListsEverySetting(t *testing.T) {
	doc, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`"((?:STEWRD|OTEL)_[A-Z0-9_]+)"`)
	seen := map[string]bool{}
	for _, dir := range []string{".", "../../internal"} {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				seen[m[1]] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) < 20 {
		t.Fatalf("found only %d settings; is the scan broken?", len(seen))
	}
	for name := range seen {
		if name == "STEWRD_TEST_DATABASE_URL" { // tests only
			continue
		}
		if !strings.Contains(string(doc), "`"+name+"`") {
			t.Errorf("%s is read by the code but missing from docs/configuration.md", name)
		}
	}
}

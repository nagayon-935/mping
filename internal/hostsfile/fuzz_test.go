package hostsfile

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Any pattern either fails or yields at most maxPatternExpansion non-empty
// hosts; it never panics.
func FuzzExpandHostPattern(f *testing.F) {
	for _, seed := range []string{
		"10.0.0.1-20", "10.0.0.250-10.0.1.5", "192.0.2.0/28", "2001:db8::/126",
		"core-sw{01..12}.lab", "a{1..3}b{1..3}", "{9223372036854775806..9223372036854775807}",
		"{-5..5}", "{1..}", "10.0.0.1-0", "255.255.255.255-255", "::1", "host",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, pattern string) {
		if pattern == "" {
			return // Entry.UnmarshalYAML rejects an empty host before expansion
		}
		hosts, err := expandHostPattern(pattern)
		if err != nil {
			return
		}
		if len(hosts) == 0 || len(hosts) > maxPatternExpansion {
			t.Fatalf("expandHostPattern(%q) = %d hosts", pattern, len(hosts))
		}
		for _, h := range hosts {
			if h == "" {
				t.Fatalf("expandHostPattern(%q) produced an empty host", pattern)
			}
		}
	})
}

// A hosts file of any content parses or fails without panicking, and a
// successful parse stays within the documented target limit.
func FuzzParseYAML(f *testing.F) {
	for _, seed := range []string{
		"hosts:\n  - 1.1.1.1\n",
		"hosts:\n  - {host: 10.0.0.1-3, name: x}\ngroups:\n  - name: g\n    hosts: [a{1..2}]\n",
		"interval: 1000\ntimeout: 2000\nthresholds:\n  rtt-warn: 5\n",
		"hosts: [1.1.1.1]\n---\nhosts: [2.2.2.2]\n",
		"groups:\n  - name: g\n    include: missing.yaml\n",
		"hosts:\n  - &a 1.1.1.1\n  - *a\n",
	} {
		f.Add([]byte(seed))
	}
	// Includes may name absolute, "~/" or "../" paths: never let fuzzing read
	// the host's files. Every include behaves as a missing file.
	orig := includeReader
	includeReader = func(string) ([]Entry, error) { return nil, fs.ErrNotExist }
	f.Cleanup(func() { includeReader = orig })
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "hosts.yaml")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		doc, err := Parse(path)
		if err != nil {
			return
		}
		total := len(doc.Hosts)
		for _, g := range doc.Groups {
			total += len(g.Hosts)
		}
		if total > maxHostsFileTargets {
			t.Fatalf("parsed %d targets, limit %d", total, maxHostsFileTargets)
		}
	})
}

// A NetBox CSV export of any content parses or fails without panicking.
func FuzzParseNetBoxCSV(f *testing.F) {
	for _, seed := range []string{
		"Address,Status,DNS Name\n10.0.0.1/24,Active,a.example\n",
		"ID,Address,Status\n1,2001:db8::1/64,Reserved\n",
		"# comment\n\nAddress\n\"10.0.0.2/32\"\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "hosts.csv")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		doc, err := Parse(path)
		if err == nil && len(doc.Hosts) > maxHostsFileTargets {
			t.Fatalf("parsed %d hosts, limit %d", len(doc.Hosts), maxHostsFileTargets)
		}
	})
}

package report

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPathFormat(t *testing.T) {
	for _, tt := range []struct {
		input, path, format string
		valid               bool
	}{
		{"result.json", "result.json", "json", true},
		{"result.CSV", "result.CSV", "csv", true},
		{" result.JSON ", "result.JSON", "json", true},
		{"result", "result.json", "json", true},
		{"/tmp/folder.csv/result", "/tmp/folder.csv/result.json", "json", true},
		{"result.txt", "", "", false},
		{" ", "", "", false},
		{"/tmp/", "", "", false},
		{"..", "", "", false},
	} {
		path, format, err := PathFormat(tt.input)
		if path != tt.path || format != tt.format || (err == nil) != tt.valid {
			t.Fatalf("%q -> %q/%q (%v)", tt.input, path, format, err)
		}
	}
}

func TestReportOwnerFollowsInvoker(t *testing.T) {
	for _, tt := range []struct {
		name             string
		uid, gid, euid   int
		sudoUID, sudoGID string
		want             fileOwner
		valid            bool
	}{
		{"normal user ignores environment", 501, 20, 501, "0", "0", fileOwner{501, 20}, true},
		{"setuid uses real IDs", 501, 20, 0, "999", "999", fileOwner{501, 20}, true},
		{"sudo restores invoker", 0, 0, 0, "501", "20", fileOwner{501, 20}, true},
		{"direct root", 0, 0, 0, "", "", fileOwner{0, 0}, true},
		{"invalid uid", 0, 0, 0, "bad", "20", fileOwner{}, false},
		{"missing gid", 0, 0, 0, "501", "", fileOwner{}, false},
		{"negative uid", 0, 0, 0, "-1", "20", fileOwner{}, false},
		{"sentinel uid", 0, 0, 0, "4294967295", "20", fileOwner{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			owner, err := ownerForCaller(tt.uid, tt.gid, tt.euid, func(key string) string {
				if key == "SUDO_UID" {
					return tt.sudoUID
				}
				return tt.sudoGID
			})
			if (err == nil) != tt.valid || (err == nil && owner != tt.want) {
				t.Fatalf("owner=%+v err=%v", owner, err)
			}
		})
	}
}

func TestReportFileIsPrivateAndOwnedByInvoker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.csv")
	if err := Write(path, "csv", Report{SchemaVersion: 1}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("report mode=%o", info.Mode().Perm())
	}
	owner, err := ownerForCaller(os.Getuid(), os.Getgid(), os.Geteuid(), os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	if int(stat.Uid) != owner.uid {
		t.Fatalf("report uid=%d want=%d", stat.Uid, owner.uid)
	}
	if os.Geteuid() == 0 && int(stat.Gid) != owner.gid {
		t.Fatalf("report gid=%d want=%d", stat.Gid, owner.gid)
	}
}

func TestWriteSupportsJSONAndCSV(t *testing.T) {
	dir := t.TempDir()
	for format, marker := range map[string]string{"csv": "captured_at,target_id", "json": `"schema_version"`} {
		path := filepath.Join(dir, "r."+format)
		if err := Write(path, format, fullReport()); err != nil {
			t.Fatalf("Write(%s): %v", format, err)
		}
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), marker) {
			t.Fatalf("%s report missing %q (err=%v)", format, marker, err)
		}
	}
}

func TestWriteRejectsInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	if err := Write(filepath.Join(dir, "x"), "xml", Report{}); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unsupported format error = %v", err)
	}
	if err := Write(filepath.Join(dir, "missing", "x"), "csv", Report{}); err == nil || !strings.Contains(err.Error(), "create report") {
		t.Fatalf("missing dir error = %v", err)
	}
	existing := filepath.Join(dir, "exists")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Write(existing, "csv", Report{}); err == nil || !strings.Contains(err.Error(), "choose a new path") {
		t.Fatalf("existing path error = %v", err)
	}
	if data, _ := os.ReadFile(existing); string(data) != "keep" {
		t.Fatalf("existing file overwritten: %q", data)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".mping-report-") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestWriteFailsWhenOwnerCannotBeDetermined(t *testing.T) {
	orig := callerOwner
	t.Cleanup(func() { callerOwner = orig })
	callerOwner = func() (fileOwner, error) { return fileOwner{}, errors.New("invalid SUDO_UID") }
	path := filepath.Join(t.TempDir(), "x")
	if err := Write(path, "csv", Report{}); err == nil || !strings.Contains(err.Error(), "SUDO_UID") {
		t.Fatalf("expected owner error, got %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("report must not be published on owner failure: %v", err)
	}
}

func TestSetReportOwner(t *testing.T) {
	tests := []struct {
		name    string
		euid    int
		closed  bool // chown on a closed file fails, so success proves chown was never attempted
		owner   fileOwner
		wantErr string // empty: no error expected
	}{
		{name: "no-op for non-root", euid: 501, closed: true, owner: fileOwner{uid: 1, gid: 1}},
		// Chowning to the file's current owner succeeds without privileges.
		{name: "chowns as root", euid: 0, owner: fileOwner{uid: os.Getuid(), gid: os.Getgid()}},
		{name: "wraps chown failure", euid: 0, closed: true, wantErr: "set report owner"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := geteuid
			t.Cleanup(func() { geteuid = orig })
			geteuid = func() int { return tt.euid }
			f, err := os.CreateTemp(t.TempDir(), "o")
			if err != nil {
				t.Fatal(err)
			}
			if tt.closed {
				f.Close()
			} else {
				defer f.Close()
			}

			err = setReportOwner(f, tt.owner)

			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("setReportOwner: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("setReportOwner error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestWriteRemovesTempFileWhenOwnerChownFails(t *testing.T) {
	origE, origO := geteuid, callerOwner
	t.Cleanup(func() { geteuid, callerOwner = origE, origO })
	geteuid = func() int { return 0 }
	// uid 0 chown fails for non-root; as real root it succeeds, so skip there.
	if os.Getuid() == 0 {
		t.Skip("chown to root succeeds when running as root")
	}
	callerOwner = func() (fileOwner, error) { return fileOwner{uid: 0, gid: 0}, nil }
	dir := t.TempDir()
	path := filepath.Join(dir, "x")
	if err := Write(path, "csv", Report{}); err == nil || !strings.Contains(err.Error(), "set report owner") {
		t.Fatalf("expected chown error, got %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("expected empty dir, found %d entries", len(entries))
	}
}

package main

import (
	"slices"
	"testing"
)

func TestBrowserCommandNeverStartsTheBrowserAsRoot(t *testing.T) {
	const url = "http://127.0.0.1:8080/#token=x"
	tests := []struct {
		name     string
		goos     string
		euid     int
		sudoUser string
		want     []string
	}{
		{"darwin as a user", "darwin", 501, "", []string{"open", url}},
		{"darwin under sudo runs as the caller", "darwin", 0, "alice", []string{"sudo", "-u", "alice", "--", "open", url}},
		{"darwin as root with no caller", "darwin", 0, "", nil},
		{"darwin under sudo from root", "darwin", 0, "root", nil},
		{"linux as a user", "linux", 1000, "", []string{"xdg-open", url}},
		{"linux under sudo runs as the caller", "linux", 0, "alice", []string{"sudo", "-u", "alice", "--", "xdg-open", url}},
		{"linux as root with no caller", "linux", 0, "", nil},
		{"linux under sudo from root", "linux", 0, "root", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			got := browserCommand(tt.goos, tt.euid, tt.sudoUser, url)

			// Assert
			if !slices.Equal(got, tt.want) {
				t.Fatalf("browserCommand = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBrowserEnvDropsTheWebToken(t *testing.T) {
	// Act
	env := browserEnv([]string{"HOME=/h", "MPING_WEB_TOKEN=secret", "PATH=/bin"})

	// Assert
	if !slices.Equal(env, []string{"HOME=/h", "PATH=/bin"}) {
		t.Fatalf("browserEnv = %q", env)
	}
}

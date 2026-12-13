package stats

import (
	"reflect"
	"testing"
	"time"
)

func TestGetPortViewMatchesFullViewPortFields(t *testing.T) {
	// Arrange
	target := NewTargetStats("example.com")
	target.SetDisplayName("shown")
	r1 := NewPortCheckResult(443, "tcp")
	r1.SetResult("Open", 5*time.Millisecond)
	r2 := NewPortCheckResult(53, "udp")
	r2.SetResult("Filtered", 2*time.Millisecond)
	target.SetPortResults([]*PortCheckResult{r1, r2})

	// Act
	got := target.GetPortView()
	full := target.GetViewWindow(0)

	// Assert
	if got.ID != full.ID || got.Host != full.Host {
		t.Fatalf("ID/Host = %d/%q, want %d/%q", got.ID, got.Host, full.ID, full.Host)
	}
	if !reflect.DeepEqual(got.PortResults, full.PortResults) {
		t.Fatalf("PortResults = %+v, want %+v", got.PortResults, full.PortResults)
	}
}

func TestGetPortViewSkipsUnrelatedMonitorData(t *testing.T) {
	// Arrange
	target := NewTargetStats("example.com")
	target.SetIP("1.1.1.1")
	target.MTR().EnsureLen(2)
	target.MTR().SetIP(1, "10.0.0.1", HopAnnotation{})
	target.MTR().SetError("boom")
	r := NewPortCheckResult(80, "tcp")
	r.SetResult("Open", time.Millisecond)
	target.SetPortResults([]*PortCheckResult{r})

	// Act
	got := target.GetPortView()

	// Assert
	if got.MTRHops != nil || got.MTRError != "" || got.IPHistory != nil || got.IP != "" {
		t.Fatalf("unrelated data copied: %+v", got)
	}
	if len(got.PortResults) != 1 {
		t.Fatalf("PortResults = %d, want 1", len(got.PortResults))
	}
}

func TestFormatASN(t *testing.T) {
	tests := []struct {
		name   string
		number string
		org    string
		want   string
	}{
		{"number and org", "AS15169", "Google LLC", "AS15169 Google LLC"},
		{"number only, org unknown", "AS15169", "", "AS15169"},
		{"empty number", "", "Google LLC", ""},
		{"both empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatASN(tt.number, tt.org); got != tt.want {
				t.Errorf("FormatASN(%q, %q) = %q, want %q", tt.number, tt.org, got, tt.want)
			}
		})
	}
}

func TestFormatHop(t *testing.T) {
	tests := []struct {
		name, ip, asn, org, ptr, want string
	}{
		{"no responder", "", "AS1", "Org", "name", "*"},
		{"address only", "10.0.0.1", "", "", "", "10.0.0.1"},
		{"with AS", "8.8.8.8", "AS15169", "Google LLC", "", "8.8.8.8(AS15169 Google LLC)"},
		{"with PTR", "8.8.8.8", "", "", "dns.google", "8.8.8.8 dns.google"},
		{"with both", "8.8.8.8", "AS15169", "", "dns.google", "8.8.8.8(AS15169) dns.google"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatHop(tt.ip, tt.asn, tt.org, tt.ptr); got != tt.want {
				t.Errorf("FormatHop = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPathMTUConfidenceAndDestination(t *testing.T) {
	target := NewTargetStats("router")
	target.SetPathMTU(PathMTUInfo{IP: "2001:db8::1", MTU: 1450, Payload: 1402, Source: "os", Status: "estimated"})
	target.SetIP("2001:db8::1")
	view := target.GetView()
	if view.PathMTU != 1450 || view.PMTU != 1402 || view.PMTUSource != "os" || view.PMTUStatus != "estimated" {
		t.Fatalf("view lost PMTU confidence: %+v", view)
	}
	snapshot := BuildSnapshot([]*TargetStats{target}, nil).Targets[0]
	if snapshot.PathMTU != 1450 || snapshot.PMTU != 1402 || snapshot.PMTUStatus != "estimated" || snapshot.PMTUSource != "os" {
		t.Fatalf("export lost PMTU confidence: %+v", snapshot)
	}
	target.SetIP("2001:db8::2")
	view = target.GetView()
	if view.PathMTU != 0 || view.PMTU != 0 || view.PMTUStatus != "" || view.PMTUSource != "" {
		t.Fatalf("changed IP retained old path's PMTU: %+v", view)
	}
}

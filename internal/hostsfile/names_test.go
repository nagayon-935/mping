package hostsfile

import (
	"reflect"
	"testing"
)

func TestResolveNetBoxNames_CollisionRules(t *testing.T) {
	tests := []struct {
		name     string
		rows     []netBoxRow
		reserved []Entry
		want     []string
	}{
		{
			name: "base name equal to own host is kept",
			rows: []netBoxRow{{host: "gw", baseName: "gw"}},
			want: []string{"gw"},
		},
		{
			name: "base name equal to another row host is qualified",
			rows: []netBoxRow{
				{host: "10.0.0.1", baseName: "10.0.0.2", iface: "eth0"},
				{host: "10.0.0.2", baseName: "web"},
			},
			want: []string{"10.0.0.2 (eth0)", "web"},
		},
		{
			name:     "base name equal to a reserved host is qualified",
			rows:     []netBoxRow{{host: "10.0.0.1", baseName: "core"}},
			reserved: []Entry{{Host: "core"}},
			want:     []string{"core (10.0.0.1)"},
		},
		{
			name:     "base name equal to a reserved name is qualified",
			rows:     []netBoxRow{{host: "10.0.0.1", baseName: "core"}},
			reserved: []Entry{{Host: "10.0.0.9", Name: "core"}},
			want:     []string{"core (10.0.0.1)"},
		},
		{
			name: "duplicate base names are qualified with interface or host",
			rows: []netBoxRow{
				{host: "10.0.0.1", baseName: "web", iface: "eth0"},
				{host: "10.0.0.2", baseName: "web"},
			},
			want: []string{"web (eth0)", "web (10.0.0.2)"},
		},
		{
			name: "identical candidates get interface and host",
			rows: []netBoxRow{
				{host: "10.0.0.1", baseName: "web", iface: "eth0"},
				{host: "10.0.0.2", baseName: "web", iface: "eth0"},
			},
			want: []string{"web (eth0 10.0.0.1)", "web (eth0 10.0.0.2)"},
		},
		{
			name: "rows without base name stay unnamed",
			rows: []netBoxRow{{host: "10.0.0.1"}},
			want: []string{""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var names []string
			for _, e := range resolveNetBoxNames(tt.rows, tt.reserved) {
				names = append(names, e.Name)
			}
			if !reflect.DeepEqual(names, tt.want) {
				t.Fatalf("names = %q, want %q", names, tt.want)
			}
		})
	}
}

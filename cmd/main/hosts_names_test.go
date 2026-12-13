package main

import (
	"testing"

	"github.com/nagayon-935/mping/internal/hostsfile"
)

func TestValidateHostsDoc_NamesFirstErrorAndEdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		doc     hostsfile.Document
		wantErr string
	}{
		{
			name: "duplicate name reported before a later host collision",
			doc: hostsfile.Document{
				Hosts: []hostsfile.Entry{
					{Host: "10.0.0.1", Name: "a"},
					{Host: "10.0.0.2", Name: "a"},
					{Host: "10.0.0.3", Name: "10.0.0.1"},
				},
			},
			wantErr: `duplicate name "a": names must be unique`,
		},
		{
			name: "host collision reported before a later duplicate",
			doc: hostsfile.Document{
				Hosts: []hostsfile.Entry{
					{Host: "10.0.0.1", Name: "10.0.0.2"},
					{Host: "10.0.0.2"},
					{Host: "10.0.0.3", Name: "b"},
					{Host: "10.0.0.4", Name: "b"},
				},
			},
			wantErr: `name "10.0.0.2" is also used as a host by another entry`,
		},
		{
			name: "name equal to own host that is listed twice collides",
			doc: hostsfile.Document{
				Hosts: []hostsfile.Entry{{Host: "gw", Name: "gw"}, {Host: "gw"}},
			},
			wantErr: `name "gw" is also used as a host by another entry`,
		},
		{
			name: "name equal to a grouped entry's host collides",
			doc: hostsfile.Document{
				Hosts:  []hostsfile.Entry{{Host: "10.0.0.1", Name: "10.0.0.2"}},
				Groups: []hostsfile.Group{{Name: "G", Hosts: []hostsfile.Entry{{Host: "10.0.0.2"}}}},
			},
			wantErr: `name "10.0.0.2" is also used as a host by another entry`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateHostsDoc(tt.doc)
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

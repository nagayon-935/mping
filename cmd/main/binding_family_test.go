package main

import "testing"

func TestValidateBindingUnmapsIPv4MappedSource(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config
		wantErr bool
	}{
		{"-6 with mapped IPv4 source", config{ipv6Only: true, sourceAddr: "::ffff:192.0.2.1"}, true},
		{"-4 with mapped IPv4 source", config{ipv4Only: true, sourceAddr: "::ffff:192.0.2.1"}, false},
		{"-6 with native IPv6 source", config{ipv6Only: true, sourceAddr: "2001:db8::1"}, false},
		{"-4 with native IPv6 source", config{ipv4Only: true, sourceAddr: "2001:db8::1"}, true},
		{"-6 with IPv4 source", config{ipv6Only: true, sourceAddr: "192.0.2.1"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateBinding(tt.cfg); (err != nil) != tt.wantErr {
				t.Fatalf("validateBinding error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

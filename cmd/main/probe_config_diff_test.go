package main

import (
	"reflect"
	"slices"
	"testing"
	"unsafe"
)

// settable returns an addressable, writable view of an unexported field.
func settable(v reflect.Value) reflect.Value {
	return reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
}

// mutateField changes one config field to a non-zero value.
func mutateField(t *testing.T, cfg *config, name string) {
	t.Helper()
	f := settable(reflect.ValueOf(cfg).Elem().FieldByName(name))
	switch f.Kind() {
	case reflect.String:
		f.SetString("x")
	case reflect.Bool:
		f.SetBool(true)
	case reflect.Int, reflect.Int64:
		f.SetInt(7)
	case reflect.Float64:
		f.SetFloat(7)
	case reflect.Slice:
		if f.Type() == reflect.TypeOf([]probeSpec(nil)) {
			f.Set(reflect.ValueOf([]probeSpec{{name: "a", ssh: "a"}}))
		} else {
			f.Set(reflect.ValueOf([]string{"a"}))
		}
	case reflect.Struct:
		settable(f.Field(0)).SetInt(7) // thresholds: first field is a Duration
	default:
		t.Fatalf("field %s: unsupported kind %s in test", name, f.Kind())
	}
}

func walkTypes(t reflect.Type, visit func(reflect.Type)) {
	visit(t)
	switch t.Kind() {
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			walkTypes(t.Field(i).Type, visit)
		}
	case reflect.Slice:
		walkTypes(t.Elem(), visit)
	}
}

func TestDiffProbeConfigAllFieldsSupported(t *testing.T) {
	walkTypes(reflect.TypeOf(config{}), func(ft reflect.Type) {
		reflectValue(reflect.Zero(ft)) // must not panic
	})
}

func TestDiffProbeConfigAllFieldsClassified(t *testing.T) {
	wantNames := map[string]string{
		"intervalMs": "interval", "timeoutMs": "timeout", "hostsFile": "hostsFile",
		"ifaceName": "interface", "sourceAddr": "source", "packetSize": "size",
		"count": "count", "mtuEnabled": "discovery-mtu", "asnEnabled": "asn",
		"ptrEnabled": "ptr", "ipv4Only": "ipv4", "ipv6Only": "ipv6",
		"portSpecs": "port", "httpURLs": "http", "dnsServer": "dns-server",
		"resolveAll": "resolve-all", "httpFollowRedirects": "http-follow-redirects",
	}
	classes := map[string]string{
		"intervalMs": "rebuild", "timeoutMs": "rebuild", "hostsFile": "rebuild",
		"ifaceName": "rebuild", "sourceAddr": "rebuild", "packetSize": "rebuild",
		"count": "rebuild", "mtuEnabled": "rebuild", "asnEnabled": "rebuild",
		"ptrEnabled": "rebuild", "ipv4Only": "rebuild", "ipv6Only": "rebuild",
		"portSpecs": "rebuild", "httpURLs": "rebuild", "dnsServer": "rebuild",
		"resolveAll": "rebuild", "httpFollowRedirects": "rebuild",
		"trace": "route", "mtr": "route",
		"duration": "excluded", "webEnabled": "excluded", "webPort": "excluded",
		"thresholds": "excluded", "healthFailures": "excluded",
		"healthRecoveries": "excluded", "healthWindow": "excluded",
		"checkConfig": "excluded", "from": "excluded", "probes": "excluded",
	}
	typ := reflect.TypeOf(config{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		seen[name] = true
		class, ok := classes[name]
		if !ok {
			t.Errorf("config field %q is not classified in this test", name)
			continue
		}
		if class == "route" {
			continue // covered by TestDiffProbeConfigRouteModeTransitions
		}
		var changedCfg config
		mutateField(t, &changedCfg, name)
		got := diffProbeConfig(config{}, changedCfg)
		switch class {
		case "excluded":
			if got != nil {
				t.Errorf("excluded field %q produced diff %v, want nil", name, got)
			}
		case "rebuild":
			want, ok := wantNames[name]
			if !ok {
				t.Fatalf("rebuild field %q has no literal expected name", name)
			}
			if !slices.Equal(got, []string{want}) {
				t.Errorf("rebuild field %q: diff = %v, want [%q]", name, got, want)
			}
		default:
			t.Errorf("field %q has unknown class %q", name, class)
		}
	}
	for name := range wantNames {
		if classes[name] != "rebuild" {
			t.Errorf("wantNames lists %q which is not a rebuild field", name)
		}
	}
	for name := range classes {
		if !seen[name] {
			t.Errorf("classification lists %q but config has no such field", name)
		}
	}
}

func TestDiffProbeConfigNilAndEmptySlices(t *testing.T) {
	// Pins current behavior: nil and empty slices compare equal.
	nilCfg := config{}
	emptyCfg := config{portSpecs: []string{}, httpURLs: []string{}}
	if got := diffProbeConfig(nilCfg, emptyCfg); got != nil {
		t.Errorf("nil vs empty slices: diff = %v, want none", got)
	}
	if got := diffProbeConfig(emptyCfg, nilCfg); got != nil {
		t.Errorf("empty vs nil slices: diff = %v, want none", got)
	}
	a := config{portSpecs: []string{"80", "443"}, httpURLs: []string{"u1", "u2"}}
	b := config{portSpecs: []string{"443", "80"}, httpURLs: []string{"u2", "u1"}}
	got := diffProbeConfig(a, b)
	if !slices.Equal(got, []string{"port", "http"}) {
		t.Errorf("reordered slices: diff = %v, want [port http]", got)
	}
}

func TestDiffProbeConfigRouteModeTransitions(t *testing.T) {
	tests := []struct {
		name     string
		from, to config
		want     []string
	}{
		{"trace to mtr", config{trace: true}, config{mtr: true}, nil},
		{"mtr to trace", config{mtr: true}, config{trace: true}, nil},
		{"off to trace", config{}, config{trace: true}, []string{"traceroute/mtr"}},
		{"off to mtr", config{}, config{mtr: true}, []string{"traceroute/mtr"}},
		{"mtr to off", config{mtr: true}, config{}, []string{"traceroute/mtr"}},
		{"trace to off", config{trace: true}, config{}, []string{"traceroute/mtr"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := diffProbeConfig(tc.from, tc.to)
			if tc.want == nil && got != nil {
				t.Errorf("diff = %#v, want nil", got)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("diff = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDiffProbeConfigStableOrder(t *testing.T) {
	a := config{}
	var b config
	// Every rebuild field, in config struct declaration order.
	order := []string{"intervalMs", "timeoutMs", "hostsFile", "ifaceName", "sourceAddr", "packetSize",
		"count", "mtuEnabled", "asnEnabled", "ptrEnabled", "ipv4Only", "ipv6Only",
		"portSpecs", "httpURLs", "dnsServer", "resolveAll", "httpFollowRedirects"}
	names := map[string]string{
		"intervalMs": "interval", "timeoutMs": "timeout", "hostsFile": "hostsFile",
		"ifaceName": "interface", "sourceAddr": "source", "packetSize": "size",
		"count": "count", "mtuEnabled": "discovery-mtu", "asnEnabled": "asn",
		"ptrEnabled": "ptr", "ipv4Only": "ipv4", "ipv6Only": "ipv6",
		"portSpecs": "port", "httpURLs": "http", "dnsServer": "dns-server",
		"resolveAll": "resolve-all", "httpFollowRedirects": "http-follow-redirects",
	}
	// The order list must follow the struct's declaration order.
	typ := reflect.TypeOf(config{})
	var declared []string
	for i := 0; i < typ.NumField(); i++ {
		if _, ok := names[typ.Field(i).Name]; ok {
			declared = append(declared, typ.Field(i).Name)
		}
	}
	if !slices.Equal(declared, order) {
		t.Fatalf("struct order = %v, test order = %v", declared, order)
	}
	var want []string
	for _, f := range order {
		mutateField(t, &b, f)
		want = append(want, names[f])
	}
	for i := 0; i < 20; i++ {
		if got := diffProbeConfig(a, b); !slices.Equal(got, want) {
			t.Fatalf("diff = %v, want %v", got, want)
		}
	}
}

package pinger

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

func TestClassifyTCPError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "Closed"},
		{"reset", &net.OpError{Op: "dial", Err: syscall.ECONNRESET}, "Closed"},
		{"context deadline", context.DeadlineExceeded, "Filtered"},
		{"canceled", context.Canceled, "Filtered"},
		{"network unreachable", &net.OpError{Op: "dial", Err: syscall.ENETUNREACH}, "Error"},
		{"host unreachable", &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}, "Error"},
		{"address not available", &net.OpError{Op: "dial", Err: syscall.EADDRNOTAVAIL}, "Error"},
		{"other", errors.New("boom"), "Error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyTCPError(tt.err); got != tt.want {
				t.Errorf("classifyTCPError(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

func TestCheckTCPBadSourceIsErrorNotClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d := &net.Dialer{Timeout: time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP("192.0.2.77")}}
	if status, _ := checkTCP(context.Background(), d, ln.Addr().String()); status != "Error" {
		t.Fatalf("status = %q, want Error for a source address this host does not own", status)
	}
}

func TestCheckTCPRefusedIsClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	d := &net.Dialer{Timeout: time.Second}
	if status, _ := checkTCP(context.Background(), d, addr); status != "Closed" {
		t.Fatalf("status = %q, want Closed", status)
	}
}

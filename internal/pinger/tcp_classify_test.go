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
	d := &net.Dialer{
		Timeout: time.Second,
		Control: func(string, string, syscall.RawConn) error { return syscall.EADDRNOTAVAIL },
	}
	if status, _ := checkTCP(context.Background(), d, ln.Addr().String()); status != "Error" {
		t.Fatalf("status = %q, want Error for EADDRNOTAVAIL", status)
	}
}

func TestCheckTCPRefusedIsClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d := &net.Dialer{
		Timeout: time.Second,
		Control: func(string, string, syscall.RawConn) error { return syscall.ECONNREFUSED },
	}
	if status, _ := checkTCP(context.Background(), d, ln.Addr().String()); status != "Closed" {
		t.Fatalf("status = %q, want Closed for ECONNREFUSED", status)
	}
}

// A UDP read error is Closed only for an ICMP port unreachable; an
// unreachable host or network says nothing about the port.
func TestClassifyUDPReadError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"port unreachable", &net.OpError{Op: "read", Err: syscall.ECONNREFUSED}, "Closed"},
		{"no reply", timeoutOpError(), "Open|Filtered"},
		{"cancelled check closed the socket", net.ErrClosed, "Open|Filtered"},
		{"host unreachable", &net.OpError{Op: "read", Err: syscall.EHOSTUNREACH}, "Error"},
		{"network unreachable", &net.OpError{Op: "read", Err: syscall.ENETUNREACH}, "Error"},
		{"administratively prohibited", &net.OpError{Op: "read", Err: syscall.EACCES}, "Error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			got := classifyUDPReadError(tt.err)

			// Assert
			if got != tt.want {
				t.Errorf("classifyUDPReadError(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

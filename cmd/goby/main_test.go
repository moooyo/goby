package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveHealthcheckURL(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "default",
			env:  map[string]string{},
			want: "http://127.0.0.1:8096/healthz",
		},
		{
			name: "listen_addr_explicit",
			env:  map[string]string{"GOBY_LISTEN_ADDR": "127.0.0.1:9090"},
			want: "http://127.0.0.1:9090/healthz",
		},
		{
			name: "listen_addr_precedence_over_listen",
			env: map[string]string{
				"GOBY_LISTEN_ADDR": ":9091",
				"GOBY_LISTEN":      ":8096",
			},
			want: "http://127.0.0.1:9091/healthz",
		},
		{
			name: "listen_wildcard_port_only",
			env:  map[string]string{"GOBY_LISTEN": ":8096"},
			want: "http://127.0.0.1:8096/healthz",
		},
		{
			name: "listen_wildcard_ipv4",
			env:  map[string]string{"GOBY_LISTEN_ADDR": "0.0.0.0:8123"},
			want: "http://127.0.0.1:8123/healthz",
		},
		{
			name: "listen_wildcard_ipv6",
			env:  map[string]string{"GOBY_LISTEN_ADDR": "[::]:8124"},
			want: "http://127.0.0.1:8124/healthz",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveHealthcheckURL(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("resolveHealthcheckURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	getenv := func(k string) string {
		if k == "GOBY_LISTEN_ADDR" {
			return addr
		}
		return ""
	}

	if err := runHealthcheck(context.Background(), getenv, srv.Client()); err != nil {
		t.Fatalf("expected 200 healthcheck to pass, got %v", err)
	}

	status = http.StatusServiceUnavailable
	if err := runHealthcheck(context.Background(), getenv, srv.Client()); err == nil {
		t.Fatal("expected 503 healthcheck to fail")
	}
}

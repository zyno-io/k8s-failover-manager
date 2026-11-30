package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviderClientIPv4(t *testing.T) {
	client := providerClient(true)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	dial := client.Transport.(*http.Transport).DialContext
	address := listener.Addr().String()
	connection, err := dial(t.Context(), "tcp", address)
	if err != nil {
		t.Fatalf("dialing IPv4 loopback: %v", err)
	}
	_ = connection.Close()
	connection, err = dial(t.Context(), "tcp", "[::1]:1")
	if err == nil {
		_ = connection.Close()
		t.Fatal("IPv4 mode connected to an IPv6 address")
	}
}

func TestVerifyReservation(t *testing.T) {
	const id = "2e46158a-e315-46df-a578-f4b4e59ef50b"
	for _, tc := range []struct {
		name, owner, region, outcome string
	}{
		{name: "unattached reservation", region: "atl"},
		{name: "provider attachment rejected", region: "atl", owner: id, outcome: "instance attachment"},
		{name: "different region rejected", region: "other", outcome: "region"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/reserved-ips/"+id ||
					r.Header.Get("Authorization") != "Bearer test-token" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]reservation{"reserved_ip": {
					ID: id, Region: tc.region, IPType: "v4", Subnet: "192.0.2.20", SubnetSize: 32,
					InstanceID: tc.owner,
				}})
			}))
			defer server.Close()
			a := api{url: server.URL, token: "test-token", client: server.Client(), interval: time.Millisecond}
			config := target{ReservationID: id, Region: "atl", Prefix: "192.0.2.20/32"}
			got, err := a.reconcile(t.Context(), config, nil)
			if tc.outcome != "" {
				if err == nil || !strings.Contains(err.Error(), tc.outcome) {
					t.Fatalf("got error %v, want %q", err, tc.outcome)
				}
			} else if got != config || err != nil {
				t.Fatalf("got %+v, error %v", got, err)
			}
		})
	}
}

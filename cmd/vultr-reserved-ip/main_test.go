package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestReconcile(t *testing.T) {
	const router = "770243f5-9a31-48eb-8371-aa054a573371"
	const other = "f4acf34c-8bcc-4f17-b8e5-ed0d7bcb8b9d"
	config := target{
		ReservationID: "2e46158a-e315-46df-a578-f4b4e59ef50b",
		InstanceID:    router, Region: "region", Prefix: "192.0.2.20/32",
	}
	for _, tc := range []struct {
		name, owner, region, outcome string
		attach, timeout              bool
		wantPOSTs                    int
	}{
		{name: "verify existing attachment", owner: router},
		{name: "verify unattached", outcome: "unattached"},
		{name: "attach once", attach: true, wantPOSTs: 1},
		{name: "reconcile write after transport failure", attach: true, timeout: true, wantPOSTs: 1},
		{name: "retry existing attachment", owner: router, attach: true},
		{name: "refuse another owner", owner: other, attach: true, outcome: "different instance"},
		{name: "refuse different region", region: "another", attach: true, outcome: "region"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := tc.owner
			posts := 0
			var lock sync.Mutex
			reg := config.Region
			if tc.region != "" {
				reg = tc.region
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				lock.Lock()
				defer lock.Unlock()
				if r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("missing provider authentication")
				}
				path := "/reserved-ips/" + config.ReservationID
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/instances/"+router:
					_, _ = w.Write([]byte(`{"instance":{"id":"` + router + `","region":"region"}}`))
				case r.Method == http.MethodGet && r.URL.Path == path:
					_ = json.NewEncoder(w).Encode(map[string]reservation{"reserved_ip": {
						ID: config.ReservationID, Region: reg, IPType: "v4", Subnet: "192.0.2.20",
						SubnetSize: 32, InstanceID: owner,
					}})
				case r.Method == http.MethodPost && r.URL.Path == path+"/attach":
					posts++
					var request map[string]string
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["instance_id"] != router {
						t.Error("attach request did not include the declared router")
					}
					owner = router
					if tc.timeout {
						w.WriteHeader(http.StatusGatewayTimeout)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			a := api{url: server.URL, token: "test-token", client: server.Client(), interval: time.Millisecond}
			_, err := a.reconcile(t.Context(), config, tc.attach, nil)
			unexpectedSuccess := tc.outcome != "" && (err == nil || !strings.Contains(err.Error(), tc.outcome))
			if tc.outcome == "" && err != nil || unexpectedSuccess {
				t.Fatalf("unexpected reconcile result: %v", err)
			}
			lock.Lock()
			defer lock.Unlock()
			if posts != tc.wantPOSTs {
				t.Fatalf("sent %d attach requests, want %d", posts, tc.wantPOSTs)
			}
		})
	}
}

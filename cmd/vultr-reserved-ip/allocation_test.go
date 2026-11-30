package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

func TestReconcileAllocation(t *testing.T) {
	config := target{
		InstanceID: "770243f5-9a31-48eb-8371-aa054a573371", Region: "atl",
		Allocation: &allocation{Label: "s24-vatl-example-v4", IPType: "v4"},
	}
	for _, tc := range []struct {
		name                      string
		initial, duplicate        bool
		allocate, lostResponse    bool
		hideAfterCreate           bool
		firstError, retryError    string
		wantCreates, wantAttaches int
	}{
		{name: "recover existing on second page", initial: true, wantAttaches: 1},
		{name: "reject duplicate across pages", initial: true, duplicate: true, firstError: "multiple Vultr reservations"},
		{name: "missing with no allocation authorization", firstError: "no reservation found"},
		{name: "allocate, attach and reuse", allocate: true, wantCreates: 1, wantAttaches: 1},
		{name: "recover lost creation response", allocate: true, lostResponse: true, wantCreates: 1, wantAttaches: 1},
		{
			name:     "block a second create when the first outcome remains unknown",
			allocate: true, lostResponse: true, hideAfterCreate: true, wantCreates: 1,
			firstError: "context deadline exceeded", retryError: "already exists",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := reservation{
				ID:     "2e46158a-e315-46df-a578-f4b4e59ef50b",
				Region: config.Region, IPType: "v4", Label: config.Allocation.Label,
				Subnet: "192.0.2.20", SubnetSize: 32,
			}
			exists := tc.initial
			requests := make(chan string, 10)
			var lock sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				lock.Lock()
				defer lock.Unlock()
				switch req.Method + " " + req.URL.Path {
				case "GET /instances/" + config.InstanceID:
					_ = json.NewEncoder(w).Encode(map[string]any{"instance": map[string]string{
						"id": config.InstanceID, "region": config.Region,
					}})
				case "GET /reserved-ips":
					reservations := []reservation{}
					next := ""
					if req.URL.Query().Get("cursor") == "" {
						next = "another page"
						if tc.duplicate {
							reservations = append(reservations, r)
						}
					} else if req.URL.Query().Get("cursor") != "another page" {
						t.Error("unexpected pagination cursor")
					} else if exists {
						reservations = append(reservations, r)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"reserved_ips": reservations,
						"meta":         map[string]any{"links": map[string]string{"next": next}},
					})
				case "POST /reserved-ips":
					requests <- "create"
					var body map[string]string
					err := json.NewDecoder(req.Body).Decode(&body)
					if err != nil || body["label"] != r.Label || body["ip_type"] != r.IPType ||
						body["region"] != r.Region || len(body) != 3 {
						t.Error("wrong Vultr create request")
					}
					exists = !tc.hideAfterCreate
					if tc.lostResponse {
						w.WriteHeader(http.StatusGatewayTimeout)
						return
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]reservation{"reserved_ip": r})
				case "GET /reserved-ips/" + r.ID:
					_ = json.NewEncoder(w).Encode(map[string]reservation{"reserved_ip": r})
				case "POST /reserved-ips/" + r.ID + "/attach":
					requests <- "attach"
					r.InstanceID = config.InstanceID
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			a := api{url: server.URL, token: "test-token", client: server.Client(), interval: 5 * time.Millisecond}
			var claim allocationClaim
			if tc.allocate {
				claim = testAllocationClaim(t)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			got, err := a.reconcile(ctx, config, true, claim)
			cancel()
			checkAllocationOutcome(t, got, err, tc.firstError)
			if tc.allocate {
				got, err := a.reconcile(t.Context(), config, true, claim)
				checkAllocationOutcome(t, got, err, tc.retryError)
			}
			creates, attaches := 0, 0
			close(requests)
			for kind := range requests {
				if kind == "create" {
					creates++
				} else {
					attaches++
				}
			}
			if creates != tc.wantCreates || attaches != tc.wantAttaches {
				t.Fatalf("got %d creates and %d attaches, want %d and %d", creates, attaches, tc.wantCreates, tc.wantAttaches)
			}
		})
	}
}

func checkAllocationOutcome(t *testing.T, got target, err error, wantError string) {
	t.Helper()
	if wantError != "" {
		if err == nil || !strings.Contains(err.Error(), wantError) {
			t.Fatalf("got error %v, want %q", err, wantError)
		}
		return
	}
	if err != nil || got.Allocation != nil || got.Prefix != "192.0.2.20/32" || !uuid.MatchString(got.ReservationID) {
		t.Fatalf("expected verified reservation JSON, got %+v (error %v)", got, err)
	}
}

func testAllocationClaim(t *testing.T) allocationClaim {
	t.Helper()
	var name string
	var lock sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var claim corev1.ConfigMap
		err := json.NewDecoder(r.Body).Decode(&claim)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/namespaces/recovery/configmaps" ||
			err != nil || claim.Name == "" || len(claim.OwnerReferences) != 0 ||
			claim.Data["label"] != "s24-vatl-example-v4" {
			t.Error("invalid allocation claim")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if name != "" {
			if name != claim.Name {
				t.Error("allocation claim name changed on retry")
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"AlreadyExists","code":409}`))
			return
		}
		name = claim.Name
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(claim)
	}))
	t.Cleanup(server.Close)
	client, err := coreclient.NewForConfig(&rest.Config{
		Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, config target) error {
		return claimConfigMap(ctx, client, "recovery", config)
	}
}

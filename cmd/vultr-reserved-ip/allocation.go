package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

var allocationLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type allocation struct {
	Label  string `json:"label"`
	IPType string `json:"ip_type"`
}

func (d allocation) validate() error {
	if !allocationLabel.MatchString(d.Label) || (d.IPType != "v4" && d.IPType != "v6") {
		return errors.New("allocation needs a lowercase service label and ip_type v4 or v6")
	}
	return nil
}

func (r reservation) prefix() netip.Prefix {
	address, _ := netip.ParseAddr(r.Subnet)
	return netip.PrefixFrom(address, r.SubnetSize)
}

func (r reservation) validateAllocation(t target) error {
	prefix := r.prefix()
	address := prefix.Addr()
	if r.Label != t.Allocation.Label || r.Region != t.Region || r.IPType != t.Allocation.IPType ||
		!uuid.MatchString(r.ID) || !prefix.IsValid() || prefix.Bits() == 0 || prefix != prefix.Masked() ||
		address.Is4In6() || (r.IPType == "v4") != address.Is4() {
		return errors.New("the labelled reservation does not match the declared region, family, or provider identity")
	}
	return nil
}

func (a api) findAllocation(ctx context.Context, t target) (reservation, error) {
	var match reservation
	seen := make(map[string]bool)
	for cursor := ""; !seen[cursor]; {
		seen[cursor] = true
		query := url.Values{"per_page": {"100"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var result struct {
			ReservedIPs []reservation `json:"reserved_ips"`
			Meta        struct {
				Links struct {
					Next string `json:"next"`
				} `json:"links"`
			} `json:"meta"`
		}
		if err := a.request(ctx, http.MethodGet, "/reserved-ips?"+query.Encode(), nil, &result); err != nil {
			return reservation{}, err
		}
		if result.ReservedIPs == nil {
			return reservation{}, errors.New("reservation list response omitted reserved_ips")
		}
		for _, r := range result.ReservedIPs {
			if r.Label != t.Allocation.Label {
				continue
			}
			if match.ID != "" {
				return reservation{}, errors.New("multiple Vultr reservations share the allocation label")
			}
			if err := r.validateAllocation(t); err != nil {
				return reservation{}, err
			}
			match = r
		}
		cursor = result.Meta.Links.Next
		if cursor == "" {
			return match, nil
		}
	}
	return reservation{}, errors.New("reservation inventory repeated a pagination cursor")
}

type allocationClaim func(context.Context, target) error

func (a api) resolveAllocation(ctx context.Context, t target, claim allocationClaim) (reservation, error) {
	r, err := a.findAllocation(ctx, t)
	if err != nil || r.ID != "" {
		return r, err
	}
	if claim == nil {
		return reservation{}, errors.New("no reservation found for the allocation label")
	}
	body, err := json.Marshal(struct {
		allocation
		Region string `json:"region"`
	}{allocation: *t.Allocation, Region: t.Region})
	if err != nil {
		return reservation{}, err
	}
	if err := claim(ctx, t); err != nil {
		return reservation{}, err
	}
	// A lost response must never cause another create request. Keep the
	// claim even after success and recover the result from provider inventory.
	var created struct {
		ReservedIP reservation `json:"reserved_ip"`
	}
	createErr := a.request(ctx, http.MethodPost, "/reserved-ips", body, &created)
	if createErr == nil {
		if err := created.ReservedIP.validateAllocation(t); err != nil {
			return reservation{}, err
		}
	}
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		r, err := a.findAllocation(ctx, t)
		if err != nil {
			return reservation{}, errors.Join(createErr, err)
		}
		if r.ID != "" {
			if createErr == nil && created.ReservedIP.ID != r.ID {
				return reservation{}, errors.New("the created reservation differs from the one in inventory")
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return reservation{}, errors.Join(createErr, errors.New("reserved IP allocation was not verified"), ctx.Err())
		case <-ticker.C:
		}
	}
}

func claimInCluster(ctx context.Context, t target) error {
	config, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("access Kubernetes allocation claim: %w", err)
	}
	namespace, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return fmt.Errorf("read allocation claim namespace: %w", err)
	}
	client, err := coreclient.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for allocation claim: %w", err)
	}
	return claimConfigMap(ctx, client, strings.TrimSpace(string(namespace)), t)
}

func claimConfigMap(ctx context.Context, client coreclient.CoreV1Interface, namespace string, t target) error {
	if namespace == "" {
		return errors.New("allocation claim requires a namespace")
	}
	// Use only the stable provider label so edits to the router, family, or
	// region cannot grant another attempt for the same reservation slot.
	digest := sha256.Sum256([]byte(t.Allocation.Label))
	name := fmt.Sprintf("vultr-reservation-%x", digest)
	marker := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Data: map[string]string{
			"label": t.Allocation.Label, "ipType": t.Allocation.IPType, "region": t.Region,
		},
	}
	_, err := client.ConfigMaps(namespace).Create(ctx, marker, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("allocation claim %s/%s already exists; reconcile Vultr inventory before clearing it",
			namespace, name)
	}
	if err != nil {
		return fmt.Errorf("create allocation claim %s/%s: %w", namespace, name, err)
	}
	return nil
}

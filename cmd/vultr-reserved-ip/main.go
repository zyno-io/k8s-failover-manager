package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const vultrAPI = "https://api.vultr.com/v2"

var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

type target struct {
	ReservationID string      `json:"reservationID,omitempty"`
	InstanceID    string      `json:"instanceID"`
	Region        string      `json:"region"`
	Prefix        string      `json:"prefix,omitempty"`
	Allocation    *allocation `json:"allocation,omitempty"`
}

func (t target) validate() error {
	if !uuid.MatchString(t.InstanceID) || t.Region == "" {
		return errors.New("a region and a Vultr instance UUID are required")
	}
	if t.Allocation != nil {
		if t.ReservationID != "" || t.Prefix != "" {
			return errors.New("declare allocation or reservationID and prefix")
		}
		return t.Allocation.validate()
	}
	if !uuid.MatchString(t.ReservationID) {
		return errors.New("reservationID must be a Vultr UUID")
	}
	prefix, err := netip.ParsePrefix(t.Prefix)
	if err != nil || prefix != prefix.Masked() {
		return errors.New("a canonical IP prefix is required")
	}
	return nil
}

type api struct {
	url      string
	token    string
	client   *http.Client
	interval time.Duration
}

type reservation struct {
	ID         string `json:"id"`
	Region     string `json:"region"`
	IPType     string `json:"ip_type"`
	Subnet     string `json:"subnet"`
	SubnetSize int    `json:"subnet_size"`
	InstanceID string `json:"instance_id"`
	Label      string `json:"label"`
}

func (a api) request(ctx context.Context, method, path string, body []byte, output any) error {
	req, err := http.NewRequestWithContext(ctx, method, a.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: Vultr API returned HTTP %d", method, path, res.StatusCode)
	}
	if output != nil {
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(output); err != nil {
			return fmt.Errorf("%s %s: invalid Vultr API response: %w", method, path, err)
		}
	}
	return nil
}

func (a api) observe(ctx context.Context, t target) (bool, error) {
	var result struct {
		ReservedIP reservation `json:"reserved_ip"`
	}
	if err := a.request(ctx, http.MethodGet, "/reserved-ips/"+t.ReservationID, nil, &result); err != nil {
		return false, err
	}
	r := result.ReservedIP
	if t.Allocation != nil && r.Label != t.Allocation.Label {
		return false, errors.New("the reservation label differs from the declaration")
	}
	address, err := netip.ParseAddr(r.Subnet)
	if err != nil {
		return false, errors.New("invalid reserved IP subnet in Vultr response")
	}
	prefix := netip.PrefixFrom(address, r.SubnetSize)
	expected, _ := netip.ParsePrefix(t.Prefix)
	family := "v4"
	if prefix.Addr().Is6() {
		family = "v6"
	}
	if r.ID != t.ReservationID || r.Region != t.Region || prefix != expected || r.IPType != family {
		return false, errors.New("reservation ID, region, or prefix differs from the declaration")
	}
	switch r.InstanceID {
	case t.InstanceID:
		return true, nil
	case "":
		return false, nil
	default:
		return false, errors.New("the reserved IP is attached to a different instance")
	}
}

func (a api) verifyInstance(ctx context.Context, t target) error {
	var result struct {
		Instance struct {
			ID     string `json:"id"`
			Region string `json:"region"`
		} `json:"instance"`
	}
	if err := a.request(ctx, http.MethodGet, "/instances/"+t.InstanceID, nil, &result); err != nil {
		return err
	}
	if result.Instance.ID != t.InstanceID || result.Instance.Region != t.Region {
		return errors.New("the target instance ID or region does not match the declaration")
	}
	return nil
}

func (a api) reconcile(ctx context.Context, t target, attach bool, claim allocationClaim) (target, error) {
	if err := t.validate(); err != nil {
		return target{}, err
	}
	if err := a.verifyInstance(ctx, t); err != nil {
		return target{}, err
	}
	if t.Allocation != nil {
		r, err := a.resolveAllocation(ctx, t, claim)
		if err != nil {
			return target{}, err
		}
		t.ReservationID = r.ID
		t.Prefix = r.prefix().String()
	}
	if err := a.ensureAttachment(ctx, t, attach); err != nil {
		return target{}, err
	}
	t.Allocation = nil
	return t, nil
}

func (a api) ensureAttachment(ctx context.Context, t target, attach bool) error {
	ready, err := a.observe(ctx, t)
	if err != nil || ready {
		return err
	}
	if !attach {
		return errors.New("the declared reserved IP is unattached")
	}

	body, err := json.Marshal(map[string]string{"instance_id": t.InstanceID})
	if err != nil {
		return err
	}
	// The POST may have taken effect even if the request failed. Observe before
	// claiming success or returning an unresolved outcome. This run sends one POST.
	attachErr := a.request(ctx, http.MethodPost, "/reserved-ips/"+t.ReservationID+"/attach", body, nil)
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		ready, err := a.observe(ctx, t)
		if err != nil {
			return errors.Join(attachErr, err)
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(attachErr, errors.New("reserved IP attachment was not verified"), ctx.Err())
		case <-ticker.C:
		}
	}
}

func run(ctx context.Context, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("vultr-reserved-ip", flag.ContinueOnError)
	configPath := flags.String("config", "", "JSON reservation and instance declaration")
	tokenPath := flags.String("token-file", "/run/vultr/token", "file with the Vultr API token")
	attach := flags.Bool("attach", false, "attach the declared reserved IP if it is unattached")
	allocate := flags.Bool("allocate", false, "allow one new allocation under an in-cluster claim")
	ipv4 := flags.Bool("ipv4", false, "use IPv4 for API connections")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || flags.NArg() != 0 {
		return errors.New("provide -config with the path to a reservation declaration")
	}
	file, err := os.Open(*configPath)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	decoder := json.NewDecoder(io.LimitReader(file, 1<<16))
	decoder.DisallowUnknownFields()
	var t target
	if err := decoder.Decode(&t); err != nil {
		return fmt.Errorf("invalid reservation declaration: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("the reservation declaration must contain one JSON object")
	}
	var claim allocationClaim
	if *allocate {
		if !*attach || t.Allocation == nil {
			return errors.New("-allocate requires -attach and an allocation declaration")
		}
		claim = claimInCluster
	}
	token, err := os.ReadFile(*tokenPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(token)) == "" {
		return errors.New("the Vultr token file is empty")
	}

	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	a := api{
		url: vultrAPI, token: strings.TrimSpace(string(token)), interval: time.Second,
		client: providerClient(*ipv4),
	}
	attached, err := a.reconcile(ctx, t, *attach, claim)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(attached)
}

func providerClient(ipv4 bool) *http.Client {
	client := &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if ipv4 {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		transport.DialContext = func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", address)
		}
		client.Transport = transport
	}
	return client
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

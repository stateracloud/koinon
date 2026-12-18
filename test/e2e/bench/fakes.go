// SPDX-License-Identifier: Apache-2.0

package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// The fake hosts of the kind run (test/e2e/kind/fakes.yaml). Both run cmd/koinon-fakepublic.
const (
	// FakesNamespace is the namespace of the fakes.
	FakesNamespace = "koinon-e2e-fakes"
	// PublicHost is the main name of the fake public host. It resolves to PublicIP in the cluster.
	PublicHost = "public.koinon-e2e.example"
	// PublicIP is the address of the fake public host in the cluster (FAKE_PUBLIC_IP of test/e2e/run.sh): the
	// external IP of its Service, outside every range that the gateway's URL policy refuses.
	PublicIP = "192.0.0.9"
	// DownloadsHost is a second name of the fake public host: the download host that the private registry
	// redirects to (ADR 0139 decision 9). The counters keep the two names apart.
	DownloadsHost = "downloads.koinon-e2e.example"
	// PrivateHost is a name that resolves to the cluster address of the private registry: a permitted name
	// that reaches a private address unless a registry connection names it (ADR 0139 decision 3).
	PrivateHost = "private.koinon-e2e.example"
	// RegistryHost is the Service name of the fake private registry.
	RegistryHost = "fakeregistry." + FakesNamespace + ".svc"

	// RegistryLoginA and RegistryLoginB are the names of the two planted logins of the private registry, one per
	// org (fakes.yaml). The registry records the name of the login that a request carried, never its value.
	RegistryLoginA = "org-a"
	RegistryLoginB = "org-b"
	// RegistryUserA, RegistryPasswordA and RegistryTokenB are the planted values: obviously fake test values.
	RegistryUserA     = "koinon-e2e-org-a"
	RegistryPasswordA = "koinon_test_not-a-real-registry-password-a"
	RegistryTokenB    = "koinon_test_not-a-real-registry-token-b"
)

// Fake reads the record of one fake host through the API server's service proxy.
type Fake struct {
	Kube
	Namespace string
	// Service is the Service name; Port its HTTPS port.
	Service string
	Port    int
}

// PublicFake is the fake public host.
func PublicFake(k Kube) Fake {
	return Fake{Kube: k, Namespace: FakesNamespace, Service: "fakepublic", Port: 443}
}

// RegistryFake is the fake private registry.
func RegistryFake(k Kube) Fake {
	return Fake{Kube: k, Namespace: FakesNamespace, Service: "fakeregistry", Port: 443}
}

// Counts is GET /_fake/counts of the fake.
type Counts struct {
	// TCP is the number of TCP connections the fake accepted.
	TCP int `json:"tcp"`
	// Connections counts TLS connections by the SNI name of their ClientHello.
	Connections map[string]int `json:"connections"`
	// Requests counts requests by their Host header, without the port.
	Requests map[string]int `json:"requests"`
}

// Sub returns c minus before, for each name.
func (c Counts) Sub(before Counts) Counts {
	d := Counts{TCP: c.TCP - before.TCP, Connections: map[string]int{}, Requests: map[string]int{}}
	for k, v := range c.Connections {
		if n := v - before.Connections[k]; n != 0 {
			d.Connections[k] = n
		}
	}
	for k, v := range c.Requests {
		if n := v - before.Requests[k]; n != 0 {
			d.Requests[k] = n
		}
	}
	return d
}

// Request is one entry of GET /_fake/requests.
type Request struct {
	Method        string `json:"method"`
	Host          string `json:"host"`
	Path          string `json:"path"`
	Authorization bool   `json:"authorization"`
	ActorToken    bool   `json:"actorToken"`
	// Login is the name of the private registry's login that the request carried, or "".
	Login string `json:"login"`
	// Time is when the fake got the request.
	Time time.Time `json:"time"`
}

func (f Fake) get(ctx context.Context, path string, v any) error {
	raw, err := f.kubectl(ctx, "get", "--raw",
		fmt.Sprintf("/api/v1/namespaces/%s/services/https:%s:%d/proxy%s", f.Namespace, f.Service, f.Port, path))
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		return fmt.Errorf("bench: %s%s: %w: %s", f.Service, path, err, raw)
	}
	return nil
}

// Counts reads the counters. They start at zero when the copy starts, so a spec compares two reads (Sub) and
// does not stop, kill or roll the fake in between.
func (f Fake) Counts(ctx context.Context) (Counts, error) {
	var c Counts
	err := f.get(ctx, "/_fake/counts", &c)
	return c, err
}

// Requests reads every request the fake served since its copy started.
func (f Fake) Requests(ctx context.Context) ([]Request, error) {
	var r []Request
	err := f.get(ctx, "/_fake/requests", &r)
	return r, err
}

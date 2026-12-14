// SPDX-License-Identifier: Apache-2.0

package stateclient

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// orderAPI records the order of the calls of a copy. Its first Report waits until the stream opens or the
// Report times out, so a stream that opens during the first Report shows in the order. StreamState fails, so
// the copy fetches nothing.
type orderAPI struct {
	gatewayv1alpha1connect.GatewayStateServiceClient
	mu     sync.Mutex
	events []string
	opened chan struct{}
	once   sync.Once
}

func (o *orderAPI) record(e string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, e)
}

func (o *orderAPI) log() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.events)
}

func (o *orderAPI) Report(ctx context.Context, req *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
	if req.GetLeaving() {
		return &gwv1.ReportResponse{}, nil
	}
	o.mu.Lock()
	first := !slices.Contains(o.events, "report-start")
	o.events = append(o.events, "report-start")
	o.mu.Unlock()
	if first {
		select {
		case <-o.opened:
		case <-ctx.Done():
		}
	}
	o.record("report-end")
	return &gwv1.ReportResponse{AcksStored: true}, nil
}

func (o *orderAPI) StreamState(context.Context, *gwv1.StreamStateRequest) (gatewayv1alpha1connect.GatewayStateServiceStreamStateClientStream, error) {
	o.record("stream")
	o.once.Do(func() { close(o.opened) })
	return gatewayv1alpha1connect.GatewayStateServiceStreamStateClientStream{}, errors.New("the stream is not served in this spec")
}

var _ = Describe("the start of a gateway copy (#1775)", func() {
	It("makes its first Report before it opens the State stream, so koinon-api has its row before its first credential fetch", func(ctx SpecContext) {
		api := &orderAPI{opened: make(chan struct{})}
		c, err := New(Config{
			URL: "http://koinon-api.invalid", CopyID: "copy-order-1", Model: noopHalf{}, MCP: noopHalf{},
			Token:      func() (string, error) { return "koinon_test_not-a-real-token", nil },
			MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
			// The first Report of this spec answers when its own timeout ends, unless the stream opens first.
			ReportTimeout: 200 * time.Millisecond, ReportInterval: time.Hour,
		})
		Expect(err).NotTo(HaveOccurred())
		c.api = api
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- c.Run(runCtx) }()
		DeferCleanup(func() { cancel(); Eventually(done).Should(Receive()) })

		Eventually(api.log, racescale.D(10*time.Second), 10*time.Millisecond).Should(ContainElement("stream"))
		events := api.log()
		Expect(slices.Index(events, "report-end")).To(BeNumerically(">=", 0))
		Expect(slices.Index(events, "report-end")).To(BeNumerically("<", slices.Index(events, "stream")),
			"the first Report ends before the stream opens: %v", events)
	}, SpecTimeout(30*time.Second))
})

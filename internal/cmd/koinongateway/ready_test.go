// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type fakeGuard struct{ err error }

func (f fakeGuard) Loaded() error { return f.err }

type fakeKeys struct{ ok bool }

func (f fakeKeys) Ready() (bool, error) { return f.ok, nil }

var _ = Describe("the readiness of the pod", func() {
	It("is not ready while the guard has not reached its database", func() {
		Expect(podReady(fakeGuard{err: errors.New("not loaded")}, fakeKeys{ok: true}, true)).To(BeFalse())
	})
	It("is ready when the guard, the keys and the config are", func() {
		Expect(podReady(fakeGuard{}, fakeKeys{ok: true}, true)).To(BeTrue())
	})
	It("is not ready without a config or without its keys", func() {
		Expect(podReady(fakeGuard{}, fakeKeys{ok: true}, false)).To(BeFalse())
		Expect(podReady(fakeGuard{}, fakeKeys{ok: false}, true)).To(BeFalse())
	})
	It("is ready only while the copy is current, and never latches (#1347, #1610)", func() {
		// The source is stateclient.Client.Current: nil while a Report sent less than 10 s ago saw the copy
		// current. A stored ack plays no part, and a copy that never confirmed is not ready.
		lagErr := errors.New("no State report confirmed that the copy is current yet")
		h := readyzHandler(context.Background(), func() bool {
			return podReady(fakeGuard{}, fakeKeys{ok: true}, copyCurrent(false, func() error { return lagErr }))
		})
		code := func() int {
			rec := httptest.NewRecorder()
			h(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			return rec.Code
		}
		Expect(code()).To(Equal(http.StatusServiceUnavailable), "before the first confirmation")
		lagErr = nil
		Expect(code()).To(Equal(http.StatusOK))
		lagErr = errors.New("the last State report that confirmed the copy is current was sent 10s ago")
		Expect(code()).To(Equal(http.StatusServiceUnavailable), "the lease ran out")
		lagErr = nil
		Expect(code()).To(Equal(http.StatusOK), "the next confirmation renews it")
	})
	It("is not ready while draining", func() {
		term, stop := context.WithCancel(context.Background())
		h := readyzHandler(term, func() bool { return true })
		stop()
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
	})
	It("counts a held copy as current: it serves no revision (ADR 0107, #1610)", func() {
		Expect(copyCurrent(true, func() error { return errors.New("no report") })).To(BeTrue())
		Expect(copyCurrent(true, nil)).To(BeTrue())
		Expect(copyCurrent(false, nil)).To(BeFalse())
	})
	It("is ready with no guard and no key loader (a pod that runs the model path alone)", func() {
		Expect(podReady(nil, nil, true)).To(BeTrue())
	})
})

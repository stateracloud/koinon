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
	It("leaves the Service when a half fails to apply a State revision after the pod was ready (#1347)", func() {
		stale := false
		h := readyzHandler(context.Background(), func() bool { return true }, func() bool { return stale })
		code := func() int {
			rec := httptest.NewRecorder()
			h(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			return rec.Code
		}
		Expect(code()).To(Equal(http.StatusOK))
		stale = true
		Expect(code()).To(Equal(http.StatusServiceUnavailable))
		stale = false
		Expect(code()).To(Equal(http.StatusOK))
	})
	It("fails /readyz while the copy lags the newest State revision, and passes again after it acks (#1610)", func() {
		// The source is stateclient.Client.Stale: an error from the lag bound (10 s) until the ack is stored.
		var lagErr error
		h := readyzHandler(context.Background(), func() bool { return true }, func() bool { return lagErr != nil })
		code := func() int {
			rec := httptest.NewRecorder()
			h(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			return rec.Code
		}
		Expect(code()).To(Equal(http.StatusOK))
		lagErr = errors.New("the mcp half has not acked a State revision for 10s")
		Expect(code()).To(Equal(http.StatusServiceUnavailable))
		lagErr = nil
		Expect(code()).To(Equal(http.StatusOK))
	})
	It("keeps a latched config when the config callback turns false later", func() {
		configured := true
		h := readyzHandler(context.Background(), func() bool { return configured }, func() bool { return false })
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		Expect(rec.Code).To(Equal(http.StatusOK))
		configured = false
		rec = httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		Expect(rec.Code).To(Equal(http.StatusOK))
	})
	It("is ready with no guard and no key loader (a pod that runs the model path alone)", func() {
		Expect(podReady(nil, nil, true)).To(BeTrue())
	})
})

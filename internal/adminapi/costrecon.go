// SPDX-License-Identifier: Apache-2.0

package adminapi

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/ledger"
	"github.com/stateracloud/koinon/internal/tokens"
)

// The default and the largest span of the cost reconciliation read (issue #683). The
// reconciliation re-reads three complete days (ledger.CostReconciliationDays), so a week shows
// every outcome that can still change and the settled days before them.
const (
	defaultCostReconciliationDays = 7
	maxCostReconciliationDays     = 31
)

// ListCostReconciliations implements StrictServerInterface: the last days of the daily cost
// reconciliation of the token's org, per provider. The token's root user must be a platform admin,
// checked on every request: the figures show what the providers bill the install.
func (s *Server) ListCostReconciliations(ctx context.Context, req ListCostReconciliationsRequestObject) (ListCostReconciliationsResponseObject, error) {
	p, _ := s.actor(ctx)
	if denied, err := s.platformAdminDenied(ctx, p, "the cost reconciliation"); denied != nil || err != nil {
		if err != nil {
			st, e := s.problem(err)
			return ListCostReconciliationsdefaultJSONResponse{Body: e, StatusCode: st}, nil
		}
		return ListCostReconciliationsdefaultJSONResponse{Body: *denied, StatusCode: 403}, nil
	}
	days := defaultCostReconciliationDays
	if req.Params.Days != nil {
		days = *req.Params.Days
		if days < 1 || days > maxCostReconciliationDays {
			return ListCostReconciliationsdefaultJSONResponse{Body: Error{Error: struct {
				Code    ErrorCode    `json:"code"`
				Message string       `json:"message"`
				Reason  *ErrorReason `json:"reason,omitempty"`
			}{Code: InvalidRequest, Message: "days must be from 1 to 31"}}, StatusCode: http.StatusBadRequest}, nil
		}
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	since := pgtype.Date{Time: today.AddDate(0, 0, -(days - 1)), Valid: true}
	rows, err := store.New(s.pool).ListOrgCostReconciliations(ctx, store.ListOrgCostReconciliationsParams{OrgID: p.Org, Since: since})
	if err != nil {
		st, e := s.problem(err)
		return ListCostReconciliationsdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return ListCostReconciliations200JSONResponse(costReconciliationList(rows, days)), nil
}

// costReconciliationList groups the rows (ordered by provider name, newest day first) by provider.
func costReconciliationList(rows []store.ListOrgCostReconciliationsRow, days int) CostReconciliationList {
	out := CostReconciliationList{Days: days, Providers: []ProviderCostReconciliation{}}
	for _, r := range rows {
		n := len(out.Providers)
		if n == 0 || out.Providers[n-1].ProviderId != openapi_types.UUID(r.ProviderID.Bytes) {
			out.Providers = append(out.Providers, ProviderCostReconciliation{
				ProviderId: openapi_types.UUID(r.ProviderID.Bytes), Name: r.ProviderName, Type: r.ProviderType, Days: []CostReconciliationDay{},
			})
			n++
		}
		d := CostReconciliationDay{
			Day: openapi_types.Date{Time: r.Day.Time}, Status: CostReconciliationDayStatus(r.Status),
			LedgerUsd: ledgerUSD(r.LedgerUsd), Entries: r.Entries, Attempts: int(r.Attempts), CheckedAt: r.CheckedAt.Time,
		}
		d.ProviderUsd, d.DiffUsd = numericUSD(r.ProviderUsd), numericUSD(r.DiffUsd)
		if r.Error.Valid {
			d.Error = &r.Error.String
		}
		out.Providers[n-1].Days = append(out.Providers[n-1].Days, d)
	}
	return out
}

// platformAdminDenied is the rule of the routes that only a platform admin may read: the token's
// root user must be a platform admin, checked on every request, so demoting the admin takes the
// access away at once. It returns the 403 body when the token may not, and an error when the check
// itself failed.
func (s *Server) platformAdminDenied(ctx context.Context, p tokens.Principal, what string) (*Error, error) {
	admin, err := store.New(s.pool).IsPlatformAdmin(ctx, p.CreatedBy)
	if err != nil {
		return nil, err
	}
	if admin {
		return nil, nil
	}
	return forbidden(what + " needs a token whose root user is a platform admin"), nil
}

// numericUSD is a nullable numeric as a decimal string, or nil for NULL.
func numericUSD(n pgtype.Numeric) *string {
	if !n.Valid {
		return nil
	}
	v, err := n.Value()
	if err != nil {
		return nil
	}
	out := ledger.FormatUSD(v.(string))
	return &out
}

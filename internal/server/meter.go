package server

import (
	"context"
	"log"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/pricing"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/usage"
)

// QuotaStore is a control plane that keeps accounts' quota readings;
// controlplane's SQLiteProvider is one.
type QuotaStore interface {
	SaveQuota(ctx context.Context, accountID string, windows []proto.QuotaWindow, readErr string, at time.Time) error
	AccountQuotas(ctx context.Context) ([]controlplane.AccountQuota, error)
	LeaseAccount(ctx context.Context, accountID string) (*controlplane.AccountLease, error)
}

// startMeter meters the session's CLI from the files it writes (package
// usage). What is on disk before the CLI starts (transcripts mounted for a
// resume) was paid for already.
func (s *Session) startMeter() {
	s.meter = usage.New(s.agent, s.accountHome)
	s.meter.Skip()
	go func() {
		t := time.NewTicker(usage.Every)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
				s.meterPass()
			}
		}
	}()
}

// meterPass records what the CLI spent since the last pass, priced at list
// prices, and the account's rate limits when the CLI wrote them.
func (s *Session) meterPass() {
	if s.meter == nil {
		return
	}
	recs, quota := s.meter.Pass()
	for _, r := range recs {
		model := r.Model
		if model == "" {
			model = s.model
		}
		cost, ok := pricing.Cost(model, r.Input, r.Output, r.CacheRead, r.CacheWrite)
		if !ok && model != "" {
			log.Printf("session %s: no price for model %q; its usage is recorded at $0", s.id, model)
		}
		if s.lease != nil {
			if err := s.gw.cp.ReportUsage(context.Background(), s.lease.LeaseID, controlplane.UsageReport{
				SessionID:    s.id,
				UserID:       s.userID,
				AccountID:    s.lease.AccountID,
				Agent:        s.agent,
				Model:        model,
				InputTokens:  r.Input,
				OutputTokens: r.Output,
				CacheRead:    r.CacheRead,
				CacheCreate:  r.CacheWrite,
				CostUSD:      cost,
				Continued:    r.Continued,
			}); err != nil {
				log.Printf("session %s: record usage: %v", s.id, err)
			}
		}
		s.sendControl(proto.FrameUsage, "", proto.UsagePayload{
			InputTokens:  r.Input,
			OutputTokens: r.Output,
			CacheRead:    r.CacheRead,
			CacheCreate:  r.CacheWrite,
		})
	}
	if quota != nil && s.lease != nil {
		if qs, ok := s.gw.cp.(QuotaStore); ok {
			if err := qs.SaveQuota(context.Background(), s.lease.AccountID, quota, "", time.Now()); err != nil {
				log.Printf("session %s: save quota of account %s: %v", s.id, s.lease.AccountID, err)
			}
		}
	}
	// Last: it may end the session, and what it read is stored by then.
	if len(recs) > 0 && s.userID != "" {
		reached, err := s.gw.cp.BudgetReached(context.Background(), s.userID)
		if err != nil {
			log.Printf("session %s: check the daily budget: %v", s.id, err)
		} else if reached {
			// False once the session is ending: then there is nothing to stop.
			s.gw.TerminateSession(s.id, controlplane.EndBudget)
		}
	}
}

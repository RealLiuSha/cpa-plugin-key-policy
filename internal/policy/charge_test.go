package policy

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cpa-key-policy/internal/policy/persist"
)

// A charge counts against every period like a billed call, is on disk before
// ChargeKey returns, is booked once per request id also after a restart, and
// a key charged past its weekly limit is refused.
func TestChargeKeyBooksOnceAndCountsAgainstTheWeeklyLimit(t *testing.T) {
	clock := newTestClock(time.Date(2026, 12, 31, 15, 0, 0, 0, mustShanghai(t)))
	key := testKey(t, "member", "cpa_member")
	key.WeeklyLimitUSD = 15
	store := newStore(t, clock, []KeyConfig{key}, nil)
	headers := bearer("cpa_member")

	first, err := store.ChargeKey("member", "channels-video", 10, "download-1")
	if err != nil || first.Duplicate || !nearly(first.AmountUSD, 10) {
		t.Fatalf("charge = %+v err=%v", first, err)
	}
	// Reopening without a flush proves the charge was written synchronously.
	store = reopenStore(t, clock, store.StatePath())
	retry, err := store.ChargeKey("member", "channels-video", 10, "download-1")
	if err != nil || !retry.Duplicate {
		t.Fatalf("retry = %+v err=%v", retry, err)
	}
	for _, other := range []struct {
		item   string
		amount float64
	}{{"channels-video", 11}, {"other-item", 10}} {
		if _, err := store.ChargeKey("member", other.item, other.amount, "download-1"); !errors.Is(err, ErrChargeRequestConflict) {
			t.Fatalf("same request id for %+v = %v", other, err)
		}
	}
	if summary := store.UsageSummaryFor(keyByID(t, store, "member")); !nearly(summary.WeeklyUSD, 10) || !nearly(summary.DailyUSD, 10) || summary.Status != "normal" {
		t.Fatalf("summary after one charge = %+v", summary)
	}
	if got := admitRequest(store, "POST", "/v1/chat/completions", headers, nil); !got.Allowed {
		t.Fatalf("key within its limit refused: %+v", got)
	}

	if _, err := store.ChargeKey("member", "channels-video", 10, "download-2"); err != nil {
		t.Fatal(err)
	}
	_, models, _ := store.ModelUsageFor("member")
	if len(models) != 1 || models[0].Name != "channels-video" || models[0].Weekly.CallCount != 2 || !nearly(models[0].Weekly.TotalUSD, 20) || !models[0].Priced {
		t.Fatalf("usage by item = %+v", models)
	}
	if got := admitRequest(store, "POST", "/v1/chat/completions", headers, nil); got.Allowed || got.Reason != "weekly_exceeded" {
		t.Fatalf("key charged past its limit = %+v", got)
	}
	if events, err := store.AuditEvents("member", "charge_key", 10); err != nil || len(events) != 2 {
		t.Fatalf("charge audit events = %+v err=%v", events, err)
	}
}

// A charge that cannot be written leaves the key's usage and its request ids
// untouched, so the retry books it.
func TestChargeKeyRollsBackWhenTheLedgerCannotBeWritten(t *testing.T) {
	clock := newTestClock(time.Date(2026, 12, 31, 15, 0, 0, 0, mustShanghai(t)))
	store := newStore(t, clock, []KeyConfig{testKey(t, "member", "cpa_member")}, nil)
	usagePath := persist.UsagePath(store.StatePath())
	if err := os.RemoveAll(usagePath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(usagePath, "blocked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ChargeKey("member", "channels-video", 10, "download-1"); err == nil {
		t.Fatal("charge answered although the ledger could not be written")
	}
	if summary := store.UsageSummaryFor(keyByID(t, store, "member")); summary.WeeklyUSD != 0 {
		t.Fatalf("usage after a failed charge = %+v", summary)
	}
	if err := os.RemoveAll(usagePath); err != nil {
		t.Fatal(err)
	}
	if result, err := store.ChargeKey("member", "channels-video", 10, "download-1"); err != nil || result.Duplicate {
		t.Fatalf("retried charge = %+v err=%v", result, err)
	}
	for _, invalid := range []struct {
		id, item, requestID string
		amount              float64
		want                error
	}{
		{"nobody", "channels-video", "r", 10, ErrUnknownKey},
		{"member", "视频号", "r", 10, ErrInvalidCharge},
		{"member", "channels-video", "", 10, ErrInvalidCharge},
		{"member", "channels-video", "r", 0, ErrInvalidCharge},
		{"member", "channels-video", "r", -1, ErrInvalidCharge},
	} {
		if _, err := store.ChargeKey(invalid.id, invalid.item, invalid.amount, invalid.requestID); !errors.Is(err, invalid.want) {
			t.Fatalf("charge %+v = %v", invalid, err)
		}
	}
}

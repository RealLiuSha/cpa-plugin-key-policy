package policy

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"cpa-key-policy/internal/policy/audit"
	"cpa-key-policy/internal/policy/persist"
)

// Charge remembers one management charge by its request id, so a retried
// request is answered with its first result instead of charging twice. Only
// the latest chargesKept are kept per key.
type Charge struct {
	RequestID  string `json:"request_id"`
	Item       string `json:"item"`
	AmountNano Nano   `json:"amount_nano"`
}

const (
	chargesKept  = 64
	maxChargeUSD = 1_000
	// A charge shows up next to the models in usage reports, so its item is
	// written like a model id.
	chargeItemPattern = `^[a-z0-9][a-z0-9._-]{0,63}$`
)

var (
	chargeItem = regexp.MustCompile(chargeItemPattern)

	ErrInvalidCharge         = errors.New("invalid charge")
	ErrChargeRequestConflict = errors.New("request_id was already used for a different charge")
)

func validateCharges(charges []Charge) error {
	if len(charges) > chargesKept {
		return fmt.Errorf("a key keeps at most %d charges", chargesKept)
	}
	for _, charge := range charges {
		if strings.TrimSpace(charge.RequestID) == "" || charge.AmountNano <= 0 {
			return errors.New("a charge needs a request id and a positive amount")
		}
	}
	return nil
}

// ChargeResult is the outcome of one charge. Duplicate means the request id
// was already booked and nothing was charged again.
type ChargeResult struct {
	KeyID     string  `json:"id"`
	Item      string  `json:"item"`
	AmountUSD float64 `json:"amount_usd"`
	Duplicate bool    `json:"duplicate"`
}

// ChargeKey books a fixed amount for something other than a model call to the
// key's usage, as one call of item, and persists it before answering. Like
// billing it does not check the quota: the caller decides beforehand whether
// the key can afford it, and a key charged past its quota is refused from
// its next request on.
func (s *Store) ChargeKey(id, item string, amountUSD float64, requestID string) (ChargeResult, error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	id, item, requestID = strings.TrimSpace(id), strings.TrimSpace(item), strings.TrimSpace(requestID)
	if id == "" {
		return ChargeResult{}, errors.New("id is required")
	}
	amount := USDToNano(amountUSD)
	switch {
	case math.IsNaN(amountUSD) || amount <= 0 || amountUSD > maxChargeUSD:
		return ChargeResult{}, fmt.Errorf("%w: amount_usd must be above 0 and at most %d", ErrInvalidCharge, maxChargeUSD)
	case !chargeItem.MatchString(item):
		return ChargeResult{}, fmt.Errorf("%w: item must match %s", ErrInvalidCharge, chargeItemPattern)
	case requestID == "" || len(requestID) > maxBalanceRequestIDLen:
		return ChargeResult{}, fmt.Errorf("%w: request_id is required and at most %d bytes", ErrInvalidCharge, maxBalanceRequestIDLen)
	}
	s.mu.RLock()
	key, exists := s.keys[id]
	deduct := exists && key.BalanceMode()
	ledger, path, datasetID := s.usage, s.statePath, s.datasetID
	s.mu.RUnlock()
	if !exists {
		return ChargeResult{}, ErrUnknownKey
	}
	// The callback runs under the ledger lock, so the clock is read here.
	writtenAt := s.clock()()
	s.persistMu.Lock()
	duplicate, err := ledger.chargeAndPersist(id, Charge{RequestID: requestID, Item: item, AmountNano: amount}, deduct, func(through string, keys map[string]liveKey) error {
		return writeLive(persist.UsagePath(path), datasetID, ledger.timezone, through, keys, writtenAt)
	})
	s.persistMu.Unlock()
	if err != nil {
		if errors.Is(err, ErrChargeRequestConflict) || errors.Is(err, ErrUnknownKey) {
			return ChargeResult{}, err
		}
		return ChargeResult{}, fmt.Errorf("persist charge: %w", err)
	}
	if !duplicate {
		s.recordAudit(audit.Event{Action: "charge_key", KeyID: id, Changes: map[string]audit.Change{
			"item": {To: item}, "amount_usd": {To: amount.USD()}, "request_id": {To: requestID},
		}})
	}
	return ChargeResult{KeyID: id, Item: item, AmountUSD: amount.USD(), Duplicate: duplicate}, nil
}

// chargeAndPersist books one charge and writes the live file while mu is
// held, restoring the key when the write fails, so a charge is answered only
// once it is on disk. The cost of writing under the lock is the one noted on
// adjustBalanceAndPersist.
func (l *usageLedger) chargeAndPersist(id string, charge Charge, deduct bool, persist func(through string, keys map[string]liveKey) error) (duplicate bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	usage := l.entries[id]
	if usage == nil || usage.Cycles == nil {
		return false, ErrUnknownKey
	}
	for _, booked := range usage.Charges {
		if booked.RequestID != charge.RequestID {
			continue
		}
		if booked != charge {
			return false, ErrChargeRequestConflict
		}
		return true, nil
	}
	previous := usage.clone()
	previousDirty, previousRevision := l.dirty, l.revision
	l.recordLocked(id, charge.Item, Bucket{Calls: 1, ChargedNano: charge.AmountNano}, deduct, l.now())
	usage.Charges = append(usage.Charges, charge)
	if extra := len(usage.Charges) - chargesKept; extra > 0 {
		usage.Charges = slices.Clone(usage.Charges[extra:])
	}
	if err := persist(l.historyThrough, l.liveSnapshotLocked(l.historyThrough)); err != nil {
		l.entries[id] = previous
		l.dirty, l.revision = previousDirty, previousRevision
		return false, err
	}
	l.dirty = false
	return false, nil
}

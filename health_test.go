package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jmoiron/sqlx"
)

func TestGetHealthExposesUndecryptableStats(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	oldTotal := undecryptableStats.total.Load()
	oldRetrySent := undecryptableStats.retrySent.Load()
	oldRecovered := undecryptableStats.recovered.Load()
	oldGaveUp := undecryptableStats.gaveUp.Load()
	oldSkipped := undecryptableStats.skipped.Load()
	oldPending := undecryptableStats.pending.Load()
	t.Cleanup(func() {
		undecryptableStats.total.Store(oldTotal)
		undecryptableStats.retrySent.Store(oldRetrySent)
		undecryptableStats.recovered.Store(oldRecovered)
		undecryptableStats.gaveUp.Store(oldGaveUp)
		undecryptableStats.skipped.Store(oldSkipped)
		undecryptableStats.pending.Store(oldPending)
	})

	undecryptableStats.total.Store(7)
	undecryptableStats.retrySent.Store(5)
	undecryptableStats.recovered.Store(3)
	undecryptableStats.gaveUp.Store(1)
	undecryptableStats.skipped.Store(2)
	undecryptableStats.pending.Store(2)

	s := &server{db: db}
	rr := httptest.NewRecorder()
	s.GetHealth()(rr, httptest.NewRequest(http.MethodGet, "/health", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}

	var body struct {
		Delivery map[string]uint64 `json:"delivery"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	want := map[string]uint64{
		"undecryptable_total":      7,
		"undecryptable_retry_sent": 5,
		"undecryptable_recovered":  3,
		"undecryptable_gave_up":    1,
		"undecryptable_skipped":    2,
		"undecryptable_pending":    2,
	}
	for key, value := range want {
		if got := body.Delivery[key]; got != value {
			t.Errorf("delivery[%q] = %d, want %d", key, got, value)
		}
	}
}

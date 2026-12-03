package auth

import "testing"

// An account's status carries the latest reading of its device records, and
// the count of records removed since start adds up across readings.
func TestSetOutpostsShowsInStatus(t *testing.T) {
	store := newPickStore(t, "a1", "a2")
	for _, st := range store.Statuses() {
		if st.Outposts != nil {
			t.Fatalf("%s shows %+v before any reading", st.ID, st.Outposts)
		}
	}

	st, err := store.SetOutposts("a1", OutpostInfo{CheckedAt: 100, Total: 9, Gateway: 6, Empty: 2, Removable: 8}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outposts == nil || st.Outposts.Total != 9 || st.Outposts.Removed != 0 {
		t.Fatalf("returned status = %+v", st.Outposts)
	}

	st, err = store.SetOutposts("a1", OutpostInfo{CheckedAt: 200, Total: 7, Gateway: 5, Removable: 6}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outposts.Total != 7 || st.Outposts.Removed != 2 || st.Outposts.CheckedAt != 200 {
		t.Fatalf("second reading = %+v, want total 7 and 2 removed", st.Outposts)
	}
	if st, _ = store.SetOutposts("a1", OutpostInfo{CheckedAt: 300, Total: 3}, 3); st.Outposts.Removed != 5 {
		t.Fatalf("removed = %d, want 5 since start", st.Outposts.Removed)
	}
	if st, _ = store.SetOutposts("a1", OutpostInfo{CheckedAt: 400, Total: 3}, 0); st.Outposts.Removed != 5 {
		t.Fatalf("a reading that removed nothing must keep the count, got %d", st.Outposts.Removed)
	}

	statuses := store.Statuses()
	if statuses[0].Outposts == nil || statuses[0].Outposts.Total != 3 {
		t.Fatalf("a1 status = %+v", statuses[0].Outposts)
	}
	if statuses[1].Outposts != nil {
		t.Fatalf("a2 shows a1's reading: %+v", statuses[1].Outposts)
	}

	// The status is a copy.
	statuses[0].Outposts.Total = 99
	if got := store.Statuses()[0].Outposts.Total; got != 3 {
		t.Fatalf("changing a returned status changed the store: total %d", got)
	}

	if _, err := store.SetOutposts("nobody", OutpostInfo{Total: 1}, 0); err == nil {
		t.Fatal("an unknown account must be an error")
	}
}

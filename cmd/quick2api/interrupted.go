package main

import (
	"log"
	"time"

	"quick2api/internal/convlog"
	"quick2api/internal/reqhistory"
	"quick2api/internal/telemetry"
)

// interruptedWindow is how far back startup looks for requests the previous
// process left unfinished.
const interruptedWindow = 48 * time.Hour

// recordInterrupted closes the requests the conversation log holds open and
// adds one history row for each, with status "interrupted". The rows go to the
// history only: the statistics and the Prometheus counters stay as they were,
// as they were never told of the request either.
func recordInterrupted(requestLog *convlog.Logger, history *reqhistory.Store, window time.Duration) {
	recovered := requestLog.RecoverInterrupted(window)
	for _, r := range recovered {
		history.Add(interruptedRecord(r))
	}
	if len(recovered) > 0 {
		log.Printf("[quick2api] %d requests were cut off by the last stop; the history lists them as interrupted", len(recovered))
	}
}

// interruptedRecord is the history row of a request a stop cut off.
func interruptedRecord(r convlog.Interrupted) telemetry.RequestRecord {
	return telemetry.RequestRecord{
		ID:         r.Req,
		Timestamp:  r.Last.Unix(),
		Model:      r.Model,
		AccountID:  r.AccountID,
		Stream:     r.Stream,
		Status:     "interrupted",
		HTTPStatus: 0,
		LatencyMs:  r.Last.Sub(r.Start).Milliseconds(),
		SessionID:  r.SID,
	}
}

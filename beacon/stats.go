package main

// The count of unique beacons (a token seen for the first time) is kept in the Redis hash
// stats:beacon, field unique, no expiry. It is counted in memory and only the difference is sent
// (HINCRBY) every 8 to 12 minutes and once at shutdown, so two processes add up and the main loop
// never waits for it. A failed flush puts the difference back. A crash loses everything since the
// last successful flush (normally at most 12 minutes) plus what Redis has not snapshotted yet
// (save 900 1: up to 15 minutes). Only a number is ever logged.
//
// The flush has a client of its own with 2 s timeouts (newFlushClient). go-redis does not apply a
// context deadline to the read of the answer, only the client's ReadTimeout: with the 300 ms of the
// main client a slow Redis would still run the command after the flush gave up, and the put-back
// difference would be counted twice. A rare double count remains when the answer is lost after
// Redis ran the command (a timeout of 2 s, a connection cut): the difference is put back and sent
// again. It is accepted: a count is information only.

import (
	"context"
	"log"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	statsKey      = "stats:beacon"
	statsField    = "unique"
	statsFlushMin = 8 * time.Minute
	statsFlushVar = 4 * time.Minute // the interval is drawn anew from [min, min+var)
	statsWait     = 2 * time.Second
)

// newFlushClient is the client of the flush: a slow answer is waited for (2 s), a failed command
// is never repeated by the client.
func newFlushClient(addr string) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         addr,
		DialTimeout:  statsWait,
		ReadTimeout:  statsWait,
		WriteTimeout: statsWait,
		MaxRetries:   -1,
	})
}

// statsEvery is the time until the next flush (a variable for the tests).
var statsEvery = func() time.Duration { return statsFlushMin + rand.N(statsFlushVar) }

type uniqueStats struct {
	pending atomic.Int64
}

// add counts n new tokens.
func (u *uniqueStats) add(n int64) { u.pending.Add(n) }

// flush sends the difference; an error puts it back and returns it.
func (u *uniqueStats) flush(rdb *redis.Client) error {
	n := u.pending.Swap(0)
	if n == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), statsWait)
	defer cancel()
	if err := rdb.HIncrBy(ctx, statsKey, statsField, n).Err(); err != nil {
		u.pending.Add(n)
		return err
	}
	return nil
}

// run flushes at random intervals until ctx ends, then once more, then closes rdb (the client of
// the flush, not the main one) and done.
func (u *uniqueStats) run(ctx context.Context, rdb *redis.Client, logger *log.Logger, done chan<- struct{}) {
	defer close(done)
	defer rdb.Close()
	try := func() {
		if u.flush(rdb) != nil { // no text of the error: it could hold a key
			logger.Printf("warning: Redis stats write failed (kept for the next time)")
		}
	}
	for {
		t := time.NewTimer(statsEvery())
		select {
		case <-ctx.Done():
			t.Stop()
			try()
			return
		case <-t.C:
			try()
		}
	}
}

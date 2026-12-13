package main

import (
	"bufio"
	"context"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeRedis speaks enough RESP for go-redis: EVALSHA (NOSCRIPT, so the client sends EVAL), EVAL
// of the beacon script (HSETNX semantics) and HINCRBY. down closes every connection.
type fakeRedis struct {
	mu   sync.Mutex
	h    map[string]map[string]string
	down bool
	slow time.Duration // HINCRBY answers this late (it runs at once)
	addr string
}

func newFakeRedis(t *testing.T) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRedis{h: map[string]map[string]string{}, addr: ln.Addr().String()}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func readCmd(br *bufio.Reader) []string {
	line, err := br.ReadString('\n')
	if err != nil || len(line) < 3 || line[0] != '*' {
		return nil
	}
	n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
	var args []string
	for i := 0; i < n; i++ {
		l, err := br.ReadString('\n')
		if err != nil {
			return nil
		}
		size, _ := strconv.Atoi(strings.TrimSpace(l[1:]))
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil
		}
		args = append(args, string(buf[:size]))
	}
	return args
}

func (f *fakeRedis) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		a := readCmd(br)
		if a == nil {
			return
		}
		f.mu.Lock()
		if f.down {
			f.mu.Unlock()
			return
		}
		out := "-ERR unknown command\r\n"
		switch strings.ToUpper(a[0]) {
		case "EVALSHA":
			out = "-NOSCRIPT No matching script\r\n"
		case "EVAL": // EVAL script 1 key resolver ttl
			if f.h[a[3]] == nil {
				f.h[a[3]] = map[string]string{}
			}
			if _, ok := f.h[a[3]]["resolver_ip"]; ok {
				out = ":0\r\n"
			} else {
				f.h[a[3]]["resolver_ip"] = a[4]
				out = ":1\r\n"
			}
		case "HINCRBY":
			if f.h[a[1]] == nil {
				f.h[a[1]] = map[string]string{}
			}
			n, _ := strconv.ParseInt(f.h[a[1]][a[2]], 10, 64)
			d, _ := strconv.ParseInt(a[3], 10, 64)
			f.h[a[1]][a[2]] = strconv.FormatInt(n+d, 10)
			out = ":" + f.h[a[1]][a[2]] + "\r\n"
			if f.slow > 0 {
				f.mu.Unlock()
				time.Sleep(f.slow)
				f.mu.Lock()
			}
		}
		f.mu.Unlock()
		io.WriteString(c, out)
	}
}

func (f *fakeRedis) stored() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h[statsKey][statsField]
}

func (f *fakeRedis) setDown(d bool) {
	f.mu.Lock()
	f.down = d
	f.mu.Unlock()
}

func (f *fakeRedis) client(t *testing.T) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: f.addr, DialTimeout: 300 * time.Millisecond, ReadTimeout: 300 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

func TestStoreCountsATokenOnlyOnce(t *testing.T) {
	f := newFakeRedis(t)
	rdb := f.client(t)
	ctx := context.Background()
	var u uniqueStats
	for i, want := range []bool{true, false, false} {
		isNew, err := store(ctx, rdb, job{token, "203.0.113.7"}, 120)
		if err != nil || isNew != want {
			t.Fatalf("call %d: %v %v, want %v", i, isNew, err, want)
		}
		if isNew {
			u.add(1)
		}
	}
	if isNew, err := store(ctx, rdb, job{"fedcba9876543210fedcba9876543210", "203.0.113.8"}, 120); err != nil || !isNew {
		t.Fatalf("second token: %v %v", isNew, err)
	}
	u.add(1)
	if n := u.pending.Load(); n != 2 {
		t.Errorf("pending %d, want 2", n)
	}
}

func TestUniqueFlushAndPutBack(t *testing.T) {
	f := newFakeRedis(t)
	rdb := f.client(t)
	var u uniqueStats
	if err := u.flush(rdb); err != nil || f.stored() != "" {
		t.Fatalf("empty flush: %v %q", err, f.stored())
	}
	u.add(3)
	f.setDown(true)
	if err := u.flush(rdb); err == nil {
		t.Fatal("a flush to a dead Redis did not fail")
	}
	if n := u.pending.Load(); n != 3 {
		t.Fatalf("after the failure pending is %d, want 3", n)
	}
	u.add(2)
	f.setDown(false)
	if err := u.flush(rdb); err != nil || f.stored() != "5" {
		t.Fatalf("flush: %v, stored %q, want 5", err, f.stored())
	}
	if n := u.pending.Load(); n != 0 {
		t.Errorf("pending %d after a flush", n)
	}
	// A second process adds to the same field.
	var v uniqueStats
	v.add(4)
	if err := v.flush(rdb); err != nil || f.stored() != "9" {
		t.Errorf("second process: %v %q, want 9", err, f.stored())
	}
}

func TestUniqueShutdownFlush(t *testing.T) {
	old := statsEvery
	statsEvery = func() time.Duration { return time.Hour }
	t.Cleanup(func() { statsEvery = old })
	f := newFakeRedis(t)
	rdb := f.client(t)
	var u uniqueStats
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go u.run(ctx, rdb, log.New(io.Discard, "", 0), done)
	u.add(7)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish")
	}
	if f.stored() != "7" {
		t.Errorf("stored %q, want 7", f.stored())
	}
}

func TestUniqueTimedFlushAndLog(t *testing.T) {
	old := statsEvery
	statsEvery = func() time.Duration { return 20 * time.Millisecond }
	t.Cleanup(func() { statsEvery = old })
	f := newFakeRedis(t)
	rdb := f.client(t)
	var u uniqueStats
	var buf strings.Builder
	var bmu sync.Mutex
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go u.run(ctx, rdb, log.New(writerFunc(func(p []byte) { bmu.Lock(); buf.Write(p); bmu.Unlock() }), "", 0), done)
	defer func() { cancel(); <-done }()
	f.setDown(true)
	u.add(2)
	time.Sleep(100 * time.Millisecond)
	f.setDown(false)
	deadline := time.Now().Add(5 * time.Second)
	for f.stored() != "2" {
		if time.Now().After(deadline) {
			t.Fatal("no timed flush after Redis came back")
		}
		time.Sleep(10 * time.Millisecond)
	}
	bmu.Lock()
	defer bmu.Unlock()
	if !strings.Contains(buf.String(), "stats write failed") || strings.Contains(buf.String(), "127.0.0.1") {
		t.Errorf("log: %q", buf.String())
	}
}

type writerFunc func([]byte)

func (w writerFunc) Write(p []byte) (int, error) { w(p); return len(p), nil }

func TestStatsInterval(t *testing.T) {
	seen := map[time.Duration]bool{}
	for i := 0; i < 2000; i++ {
		d := statsEvery()
		if d < 8*time.Minute || d >= 12*time.Minute {
			t.Fatalf("interval %v", d)
		}
		seen[d] = true
	}
	if len(seen) < 100 {
		t.Errorf("only %d distinct intervals", len(seen))
	}
}

// A slow answer (more than the 300 ms of the main client, less than 2 s) is waited for by the
// client of the flush: the difference is stored once and not put back. With the main client the
// flush times out, the difference is put back and Redis has already run the command.
func TestFlushClientWaitsForASlowRedis(t *testing.T) {
	f := newFakeRedis(t)
	f.mu.Lock()
	f.slow = 800 * time.Millisecond
	f.mu.Unlock()

	var u uniqueStats
	u.add(5)
	flushRdb := newFlushClient(f.addr)
	defer flushRdb.Close()
	if err := u.flush(flushRdb); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if u.pending.Load() != 0 || f.stored() != "5" {
		t.Errorf("pending %d, stored %q: want 0 and 5", u.pending.Load(), f.stored())
	}

	// The main client gives up and the count is doubled by the put-back: the reason for the own client.
	u.add(3)
	if err := u.flush(f.client(t)); err == nil {
		t.Fatal("the 300 ms client should have timed out")
	}
	if u.pending.Load() != 3 {
		t.Errorf("pending %d after the timeout", u.pending.Load())
	}
}

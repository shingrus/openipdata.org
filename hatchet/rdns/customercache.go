package rdns

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/outputs"
)

// The saved customer names (2026-12-13). Every rebuild of rdns_geo_layer read every row of
// public.customer_name_networks of the last 200 days: 1,843,696 /24s with 5,211,611 names, growing
// by a few hundred thousand /24s a day. The rebuild grew from 16 minutes (7 Dec) to over 30 minutes
// (13 Dec), the task's execution timeout, so Hatchet started it again while the timed-out attempt
// went on reading, and the database's disk IO budget ran out. locate now keeps the names in a file
// in the rdns dir and reads from Postgres only the rows sampled since the last read.
//
// Only locate reads or writes the file, and it is a copy of the table: a missing, unreadable or
// old file only costs one full read (as before). The table's only deletion is the sample-names
// prune of rows older than the window (sample.go), which the saved rows follow by dropping every
// row at or before the cutoff; a /24 sampled again replaces its row (a sample without a name
// removes it). A full read is made at least every customerFullReadEvery, as a safety net for
// anything the incremental read could miss.
//
// What the incremental read can miss: a row whose sampled_at is more than one hour (customerOverlap)
// older than the newest row already read, at the time the row is committed. It is not seen until the
// next full read, at most customerFullReadEvery later. sample-names sets sampled_at = now() in short
// batches, so this does not happen in normal work.
//
// Memory (measured 2026-12-13 on a local Postgres with 1.9 million synthetic /24s of 3 names each,
// peak resident memory of the test process): the old read took 1.30 GB, the first version of this
// one 2.26 GB (a map, and copies of the whole table for sorting and for the result). The rows now
// live in one slice sorted by prefix, read, merged and written in order: 1.41 GB for an incremental
// read, 1.69 GB for a full read.
const (
	// customerCacheFile is the saved file in the rdns dir.
	customerCacheFile = "customer-names.gob.gz"
	// customerCacheVersion changes with the layout of the file; another version is "no file".
	customerCacheVersion = 1
	customerCacheMagic   = "openipdata customer names"
	// customerPartialFile is the file of a full read that failed (next to customerCacheFile): the
	// rows read so far, so the next attempt continues after them (customerPartialMaxAge). It has its
	// own magic, so neither file can be read as the other.
	customerPartialFile  = "customer-names.partial.gob.gz"
	customerPartialMagic = "openipdata customer names, partial full read"
	// customerPartialMaxAge is how long after its first start a full read may be continued. A
	// partial file is not used and is removed when it is older, or its start lies in the future.
	customerPartialMaxAge = 24 * time.Hour
	// customerFullReadEvery is how old the last full read may be before the next read is a full
	// one again.
	customerFullReadEvery = 7 * 24 * time.Hour
	// customerOverlap is how far before the newest sampled_at already read the incremental read
	// starts: a row committed up to this late is still found, and a row read twice is only merged
	// twice. A row more than this older than the newest row read, at its commit, waits for the next
	// full read (see above).
	customerOverlap = time.Hour
	// customerTmpMaxAge is the age at which a temporary file left by a killed run is removed.
	customerTmpMaxAge = 6 * time.Hour
)

// Why a read was a full one (customerReadStats.FullReason); empty for an incremental read.
const (
	customerFullNoFile  = "no saved file"
	customerFullOld     = "the saved file is older than 7 days"
	customerFullUnread  = "the saved file could not be read"
	customerFullNoState = "the saved file has no read time"
	customerFullFuture  = "the saved file has a read time in the future"
)

// customerRow is one row of customer_name_networks as locate uses it: the /24 with its named hosts
// (hosts without a name are not kept, they never reach locateNamed) and the time it was sampled, in
// Unix microseconds (the precision of timestamptz, and what the file stores). A row without any name
// has an empty Net.Names.
type customerRow struct {
	Net       customerNet
	SampledAt int64
}

// sampledAfter says whether the row was sampled after t.
func (r customerRow) sampledAfter(t time.Time) bool { return r.SampledAt > t.UnixMicro() }

// prefixCmp orders prefixes by address, then by length, as the primary key orders the /24s.
func prefixCmp(a, b netip.Prefix) int {
	if c := a.Addr().Compare(b.Addr()); c != 0 {
		return c
	}
	return cmp.Compare(a.Bits(), b.Bits())
}

func rowCmp(a, b customerRow) int { return prefixCmp(a.Net.Prefix, b.Net.Prefix) }

// customerCache is the customer names read so far: the rows with at least one name in ONE slice,
// strictly increasing by prefix (no prefix twice); ReadUntil (the largest sampled_at read so far,
// never moved back) and FullReadAt (when the last full read was made).
type customerCache struct {
	ReadUntil  time.Time
	FullReadAt time.Time
	Rows       []customerRow
}

func newCustomerCache() *customerCache { return &customerCache{} }

// noteRead moves ReadUntil on to the newest sampled_at of rows read from the table, also of a row
// without a name or with a prefix that cannot be read.
func (c *customerCache) noteRead(rows []customerRow) {
	if len(rows) == 0 {
		return
	}
	newest := rows[0].SampledAt
	for _, r := range rows[1:] {
		newest = max(newest, r.SampledAt)
	}
	if t := time.UnixMicro(newest).UTC(); t.After(c.ReadUntil) {
		c.ReadUntil = t
	}
}

// appendRead adds a page of a full read. The pages come in primary key order, so the rows are only
// appended; finishFull checks that.
func (c *customerCache) appendRead(rows []customerRow) {
	c.noteRead(rows)
	for _, r := range rows {
		if r.Net.Prefix.IsValid() {
			c.Rows = append(c.Rows, r)
		}
	}
}

// sortedUnique makes rows strictly increasing by prefix: it checks first and does nothing more when
// they are; else it sorts (stable) and keeps the last of each prefix (the last one read wins).
func sortedUnique(rows []customerRow) []customerRow {
	if slices.IsSortedFunc(rows, rowCmp) {
		dup := false
		for i := 1; i < len(rows); i++ {
			if rowCmp(rows[i-1], rows[i]) == 0 {
				dup = true
				break
			}
		}
		if !dup {
			return rows
		}
	} else {
		slices.SortStableFunc(rows, rowCmp)
	}
	w := 0
	for i := range rows {
		if i+1 < len(rows) && rowCmp(rows[i], rows[i+1]) == 0 {
			continue
		}
		rows[w] = rows[i]
		w++
	}
	clear(rows[w:])
	return rows[:w]
}

// usable says whether a row stays in the cache: it has a name and was sampled after the cutoff
// (the table's own prune deletes the others).
func usable(r customerRow, cutoff int64) bool { return len(r.Net.Names) > 0 && r.SampledAt > cutoff }

// finishFull ends a full read: the rows are made strictly increasing by prefix when the pages did
// not arrive so, and the rows without a name or at or before the cutoff are dropped.
func (c *customerCache) finishFull(cutoff time.Time) {
	rows := sortedUnique(c.Rows)
	cut := cutoff.UnixMicro()
	w := 0
	for _, r := range rows {
		if usable(r, cut) {
			rows[w] = r
			w++
		}
	}
	clear(rows[w:])
	c.Rows = rows[:w]
}

// merge brings rows read from the table (any order, a prefix may be there twice; the slice is
// reordered) into the saved rows in one pass: a read row replaces the saved row of its prefix, a read
// row with no name removes it, a prefix not saved yet is inserted, and every row sampled at or before
// the cutoff is dropped. The saved slice is changed in place; new prefixes (a small number) are
// inserted from the back, which reallocates only when the slice has no room left.
func (c *customerCache) merge(read []customerRow, cutoff time.Time) {
	c.noteRead(read)
	w := 0
	for _, r := range read {
		if r.Net.Prefix.IsValid() {
			read[w] = r
			w++
		}
	}
	clear(read[w:])
	read = sortedUnique(read[:w])
	cut := cutoff.UnixMicro()

	saved := c.Rows
	var inserts []customerRow
	w, next := 0, 0
	for _, row := range saved {
		for next < len(read) && prefixCmp(read[next].Net.Prefix, row.Net.Prefix) < 0 {
			if usable(read[next], cut) {
				inserts = append(inserts, read[next])
			}
			next++
		}
		if next < len(read) && prefixCmp(read[next].Net.Prefix, row.Net.Prefix) == 0 {
			row = read[next]
			next++
		}
		if usable(row, cut) {
			saved[w] = row
			w++
		}
	}
	for ; next < len(read); next++ {
		if usable(read[next], cut) {
			inserts = append(inserts, read[next])
		}
	}
	clear(saved[w:])
	saved = saved[:w]
	if len(inserts) > 0 {
		n := len(saved)
		saved = slices.Grow(saved, len(inserts))[:n+len(inserts)]
		i, j := n-1, len(inserts)-1
		for k := len(saved) - 1; j >= 0; k-- {
			if i >= 0 && prefixCmp(saved[i].Net.Prefix, inserts[j].Net.Prefix) > 0 {
				saved[k] = saved[i]
				i--
			} else {
				saved[k] = inserts[j]
				j--
			}
		}
	}
	c.Rows = saved
}

// nets gives what readCustomerNets gives for the same table: the /24s with at least one name by
// prefix address, each with its names by host address; nil when there is none.
func (c *customerCache) nets() []customerNet {
	if len(c.Rows) == 0 {
		return nil
	}
	nets := make([]customerNet, len(c.Rows))
	for i := range c.Rows {
		nets[i] = c.Rows[i].Net
	}
	return nets
}

// takeNets is nets, and the cache lets go of its rows, so they are garbage as soon as the result is
// the only copy kept.
func (c *customerCache) takeNets() []customerNet {
	nets := c.nets()
	c.Rows = nil
	return nets
}

// customerRowOf builds the row of one table row. A row that has no name keeps its prefix (so it
// can remove a saved row); a prefix that cannot be read gives a row with no prefix, which only
// counts for ReadUntil.
func customerRowOf(prefix, country string, hosts []netip.Prefix, names []*string, at time.Time) customerRow {
	r := customerRow{SampledAt: at.UnixMicro()}
	if n, ok := customerNetOf(prefix, country, hosts, names); ok {
		r.Net = n
	} else if p, err := netip.ParsePrefix(prefix); err == nil {
		r.Net = customerNet{Prefix: p}
	}
	return r
}

// customerSource reads the table in pages. Tests use a fake one.
type customerSource interface {
	// cutoff is the start of the window, taken once for the whole read.
	cutoff(ctx context.Context) (time.Time, error)
	// full gives every row with sampled_at after cutoff and a prefix after the one in after (the
	// text of a prefix; empty = from the start), in order of prefix, in pages. Every COMPLETE page is
	// passed to add before the next one is read, so when full fails the caller has the rows of all the
	// pages before the failed one (and knows where it got to: the last row it was given).
	full(ctx context.Context, cutoff time.Time, after string, add func([]customerRow)) error
	// since gives every row with sampled_at after since.
	since(ctx context.Context, since time.Time, add func([]customerRow)) error
}

// customerReadStats says how a read was made (the counts of LocateOutput and the log line).
type customerReadStats struct {
	Read       int    // rows read from Postgres in this read
	Full       bool   // every row was read
	FullReason string // why, for a full read
	Resumed    int    // /24s taken from the partial file of an earlier attempt (0: not continued)
}

// incrementalStart is where an incremental read starts: the overlap before ReadUntil, never before
// the cutoff.
func incrementalStart(readUntil, cutoff time.Time) time.Time {
	s := readUntil.Add(-customerOverlap)
	if s.Before(cutoff) {
		return cutoff
	}
	return s
}

// fullReadDue says whether the saved file may not be used for an incremental read.
func fullReadDue(c *customerCache, now time.Time) (bool, string) {
	if c.FullReadAt.IsZero() {
		return true, customerFullNoState
	}
	age := now.Sub(c.FullReadAt)
	if age < 0 {
		// A saved time in the future (a clock set back) is not trusted.
		return true, customerFullFuture
	}
	if age >= customerFullReadEvery {
		return true, customerFullOld
	}
	return false, ""
}

// readCustomerFull makes a full read into c: every row with sampled_at after the cutoff, in the
// pages the source gives. This is the one function that reads the whole table.
func readCustomerFull(ctx context.Context, src customerSource, cutoff time.Time, c *customerCache) error {
	if err := src.full(ctx, cutoff, "", c.appendRead); err != nil {
		return err
	}
	c.finishFull(cutoff)
	return nil
}

// loadCustomerNets gives the customer names locate uses: the saved file at path, brought up to date
// with the rows sampled since it was written, or a full read when there is no usable file or the
// last full read is customerFullReadEvery old. The result is what readCustomerNets gives for the
// same table. The file is saved before the result is returned; a file that cannot be read means a
// full read, and one that cannot be written is logged (log may be nil) and the result is still
// returned. Neither is ever an error. A read of Postgres that fails is: nothing is saved then,
// except the progress of a failed full read (see fullCustomerRead), and except that a full read that
// is due only because the saved file is old falls back to the incremental read from that file (the
// next rebuild tries the full read again, and continues it).
func loadCustomerNets(ctx context.Context, src customerSource, path string, now time.Time, log func(format string, args ...any)) ([]customerNet, customerReadStats, error) {
	var st customerReadStats
	if log == nil {
		log = func(string, ...any) {}
	}
	cutoff, err := src.cutoff(ctx)
	if err != nil {
		return nil, st, err
	}
	partialPath := filepath.Join(filepath.Dir(path), customerPartialFile)
	c, err := readCustomerFile(path)
	reason, haveFile := "", false
	switch {
	case errors.Is(err, fs.ErrNotExist):
		c, reason = nil, customerFullNoFile
	case err != nil:
		c, reason = nil, customerFullUnread
	default:
		haveFile = true
		if due, why := fullReadDue(c, now); due {
			// The file is not held during the full read (memory); a failed full read reads it again.
			c, reason = nil, why
		}
	}
	fullDone := false
	if reason != "" {
		var fullErr error
		c, fullErr = fullCustomerRead(ctx, src, cutoff, now, partialPath, &st, log)
		switch {
		case fullErr == nil:
			st.Full, st.FullReason, fullDone = true, reason, true
		case !haveFile:
			return nil, st, fullErr
		default:
			log("locate: customer names: the full read failed, using the saved file")
			var rerr error
			if c, rerr = readCustomerFile(path); rerr != nil {
				return nil, st, fullErr
			}
		}
	}
	if !fullDone {
		if err := incrementalCustomerRead(ctx, src, c, cutoff, c.ReadUntil, &st); err != nil {
			return nil, st, err
		}
	}
	// A read can take longer than the overlap (the full read has a 2-hour limit), and a row sampled
	// while it ran may lie behind the page already read. So ReadUntil is never later than the time
	// this read started (the worker's clock; the overlap is far more than any difference from the
	// server's): the next incremental read starts the overlap before that and reads every such row.
	// A full read that continued an earlier attempt started then (fullCustomerRead caps it).
	if start := now.UTC(); c.ReadUntil.After(start) {
		c.ReadUntil = start
	}
	if err := writeCustomerFile(path, c, now); err != nil {
		log("locate: could not save %s: %v", customerCacheFile, err)
	} else if fullDone {
		os.Remove(partialPath)
	}
	return c.takeNets(), st, nil
}

// incrementalCustomerRead brings c up to date: the rows sampled after the overlap before from.
func incrementalCustomerRead(ctx context.Context, src customerSource, c *customerCache, cutoff, from time.Time, st *customerReadStats) error {
	var read []customerRow
	if err := src.since(ctx, incrementalStart(from, cutoff), func(rows []customerRow) {
		st.Read += len(rows)
		read = append(read, rows...)
	}); err != nil {
		return err
	}
	c.merge(read, cutoff)
	return nil
}

// fullCustomerRead makes a full read, continuing the partial file of an earlier attempt when there
// is a usable one: the file of customerPartialFile, not older than customerPartialMaxAge since the
// FIRST attempt started, not in the future, rows strictly increasing by prefix, its cursor the prefix
// of its last row. Anything else is removed and the read starts from the beginning.
//
// A full read that fails (a database error, a cancelled context) saves its rows in the partial
// file (savePartial) and returns the error, so a database too slow for the whole table in one
// attempt still gets there. A continued read also runs the incremental read from the first start, so
// the rows sampled again between the attempts are current, and caps ReadUntil at that first start.
// The caller writes the main file, and then removes the partial file.
func fullCustomerRead(ctx context.Context, src customerSource, cutoff, now time.Time, partialPath string, st *customerReadStats, log func(format string, args ...any)) (*customerCache, error) {
	c, startedAt := newCustomerCache(), now.UTC()
	after := ""
	if part, h, err := readPartialFile(partialPath); err == nil {
		if age := now.Sub(h.StartedAt); h.StartedAt.IsZero() || age < 0 || age >= customerPartialMaxAge {
			err = errCustomerFile
		} else if n := len(part.Rows); n == 0 || part.Rows[n-1].Net.Prefix.String() != h.Cursor {
			err = errCustomerFile
		}
		if err != nil {
			os.Remove(partialPath)
		} else {
			c, startedAt, after = part, h.StartedAt.UTC(), h.Cursor
			c.noteRead(c.Rows)
			st.Resumed = len(c.Rows)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		os.Remove(partialPath)
	}
	if st.Resumed > 0 {
		log("locate: customer names: full read continues after %d /24s of an earlier attempt", st.Resumed)
	} else {
		log("locate: customer names: full read starts from the beginning")
	}
	if err := src.full(ctx, cutoff, after, func(rows []customerRow) {
		st.Read += len(rows)
		c.appendRead(rows)
	}); err != nil {
		savePartial(partialPath, c, startedAt, now, log)
		return nil, err
	}
	c.finishFull(cutoff)
	if st.Resumed > 0 {
		if err := incrementalCustomerRead(ctx, src, c, cutoff, startedAt, st); err != nil {
			return nil, err
		}
		if c.ReadUntil.After(startedAt) {
			c.ReadUntil = startedAt
		}
	}
	c.FullReadAt = now.UTC()
	return c, nil
}

// savePartial writes the rows of a failed full read, when they are worth keeping: at least one /24
// with a name, strictly increasing by prefix (the pages come in primary key order, so they are; a
// slice that is not is not saved). The cursor is the prefix of the last row with a name. Only logs.
func savePartial(path string, c *customerCache, startedAt, now time.Time, log func(format string, args ...any)) {
	last := -1
	for i := range c.Rows {
		if len(c.Rows[i].Net.Names) > 0 {
			last = i
		}
	}
	if last < 0 || !strictlyIncreasing(c.Rows) {
		return
	}
	h := customerFileHeader{Magic: customerPartialMagic, Cursor: c.Rows[last].Net.Prefix.String(), StartedAt: startedAt}
	if err := writeCustomerRows(path, c, h, now); err != nil {
		log("locate: could not save %s: %v", customerPartialFile, err)
		return
	}
	log("locate: customer names: the full read failed after %d /24s; they are saved to continue it", last+1)
}

// strictlyIncreasing says whether rows are in strict prefix order (so no prefix is twice).
func strictlyIncreasing(rows []customerRow) bool {
	for i := 1; i < len(rows); i++ {
		if rowCmp(rows[i-1], rows[i]) >= 0 {
			return false
		}
	}
	return true
}

// The file: a gzip stream (fastest level) of gob values: one header, then one value per row, in
// prefix order, so the whole file is never held twice in memory. A truncated file fails in the gzip
// reader (its trailer is checked) and by the row count of the header; a file whose rows are not
// strictly increasing by prefix is not used.
type customerFileHeader struct {
	Magic      string
	Version    int
	Count      int
	ReadUntil  time.Time
	FullReadAt time.Time
	// Cursor and StartedAt are those of a partial file: the prefix of its last row, and when the
	// first attempt of the full read started. The main file has neither.
	Cursor    string
	StartedAt time.Time
}

type customerFileRow struct {
	Prefix    string
	Country   string
	IPs       []string
	PTRs      []string
	SampledAt int64 // Unix microseconds, the precision of timestamptz
}

// writeCustomerFile saves c (its rows sorted, as merge and finishFull leave them) through a
// temporary file in the same dir and a rename; two runs at once (a timed-out run is not stopped)
// each write their own temporary file.
func writeCustomerFile(path string, c *customerCache, now time.Time) error {
	return writeCustomerRows(path, c, customerFileHeader{Magic: customerCacheMagic}, now)
}

// writeCustomerRows writes the rows of c that have a name, in order, under the header h (its magic,
// and for a partial file its cursor and start; the rest is filled in here).
func writeCustomerRows(path string, c *customerCache, h customerFileHeader, now time.Time) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	removeOldCustomerTmp(dir, now)
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if err = f.Chmod(0o640); err != nil {
		return err
	}
	if err = encodeCustomerCache(f, c, h); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		os.Remove(f.Name())
		return err
	}
	return nil
}

func encodeCustomerCache(w io.Writer, c *customerCache, h customerFileHeader) error {
	bw := bufio.NewWriterSize(w, 1<<20)
	gz, err := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	if err != nil {
		return err
	}
	enc := gob.NewEncoder(gz)
	h.Version, h.ReadUntil, h.FullReadAt = customerCacheVersion, c.ReadUntil, c.FullReadAt
	for i := range c.Rows {
		if len(c.Rows[i].Net.Names) > 0 {
			h.Count++
		}
	}
	if err := enc.Encode(h); err != nil {
		return err
	}
	// One value and its two slices are reused for every row (Encode copies what it needs at once).
	var fr customerFileRow
	for i := range c.Rows {
		r := &c.Rows[i]
		if len(r.Net.Names) == 0 {
			continue
		}
		fr.Prefix, fr.Country, fr.SampledAt = r.Net.Prefix.String(), r.Net.Country, r.SampledAt
		fr.IPs, fr.PTRs = fr.IPs[:0], fr.PTRs[:0]
		for _, nm := range r.Net.Names {
			fr.IPs, fr.PTRs = append(fr.IPs, nm.IP.String()), append(fr.PTRs, nm.PTR)
		}
		if err := enc.Encode(&fr); err != nil {
			return err
		}
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return bw.Flush()
}

// removeOldCustomerTmp removes the temporary files a killed run left behind.
func removeOldCustomerTmp(dir string, now time.Time) {
	old, _ := filepath.Glob(filepath.Join(dir, customerCacheFile+".*.tmp"))
	partial, _ := filepath.Glob(filepath.Join(dir, customerPartialFile+".*.tmp"))
	for _, name := range append(old, partial...) {
		if fi, err := os.Stat(name); err == nil && now.Sub(fi.ModTime()) > customerTmpMaxAge {
			os.Remove(name)
		}
	}
}

// readCustomerFile reads the saved file. A missing file gives an error wrapping fs.ErrNotExist; any
// other problem (a wrong magic or version, a bad row, rows not in order, a truncated or damaged
// stream) gives another error that holds no content of the file.
func readCustomerFile(path string) (*customerCache, error) {
	c, _, err := readCustomerRows(path, customerCacheMagic)
	return c, err
}

// readPartialFile reads a partial file; its header has the cursor and the start of the full read.
func readPartialFile(path string) (*customerCache, customerFileHeader, error) {
	return readCustomerRows(path, customerPartialMagic)
}

func readCustomerRows(path, magic string) (*customerCache, customerFileHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, customerFileHeader{}, err
	}
	defer f.Close()
	return decodeCustomerCache(f, magic)
}

var errCustomerFile = errors.New("customer names file is not usable")

func decodeCustomerCache(r io.Reader, magic string) (*customerCache, customerFileHeader, error) {
	gz, err := gzip.NewReader(bufio.NewReaderSize(r, 1<<20))
	if err != nil {
		return nil, customerFileHeader{}, errCustomerFile
	}
	defer gz.Close()
	dec := gob.NewDecoder(bufio.NewReaderSize(gz, 1<<20))
	var h customerFileHeader
	if err := dec.Decode(&h); err != nil || h.Magic != magic || h.Version != customerCacheVersion || h.Count < 0 {
		return nil, customerFileHeader{}, errCustomerFile
	}
	c := newCustomerCache()
	c.ReadUntil, c.FullReadAt = h.ReadUntil.UTC(), h.FullReadAt.UTC()
	// The count is only a check: a damaged one must not size a huge slice. The room of 1/16 on top
	// lets the next merges insert new /24s without a new slice.
	c.Rows = make([]customerRow, 0, min(h.Count, 1<<22)+min(h.Count, 1<<22)/16+1024)
	for i := 0; i < h.Count; i++ {
		var fr customerFileRow
		if err := dec.Decode(&fr); err != nil {
			return nil, customerFileHeader{}, errCustomerFile
		}
		p, err := netip.ParsePrefix(fr.Prefix)
		if err != nil || len(fr.IPs) != len(fr.PTRs) || len(fr.IPs) == 0 {
			return nil, customerFileHeader{}, errCustomerFile
		}
		if n := len(c.Rows); n > 0 && prefixCmp(c.Rows[n-1].Net.Prefix, p) >= 0 {
			return nil, customerFileHeader{}, errCustomerFile
		}
		n := customerNet{Prefix: p, Country: fr.Country, Names: make([]customerName, len(fr.IPs))}
		for k, s := range fr.IPs {
			a, err := netip.ParseAddr(s)
			if err != nil {
				return nil, customerFileHeader{}, errCustomerFile
			}
			n.Names[k] = customerName{IP: a, PTR: fr.PTRs[k]}
		}
		c.Rows = append(c.Rows, customerRow{Net: n, SampledAt: fr.SampledAt})
	}
	// No value may follow, and reading to the end checks the gzip trailer.
	var extra customerFileRow
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, customerFileHeader{}, errCustomerFile
	}
	return c, h, nil
}

// pgCustomerSource reads the table from Postgres in pages of customerPageRows. Every error is
// scrubbed (dbError).
type pgCustomerSource struct {
	conn   *pgx.Conn
	window string
	// log gets a progress line at most once a minute (counts only); nil logs nothing.
	log func(format string, args ...any)
}

// exists says whether the table is there (sample-names has not run otherwise).
func (s pgCustomerSource) exists(ctx context.Context) (bool, error) {
	var table *string
	if err := s.conn.QueryRow(ctx, `SELECT to_regclass('public.customer_name_networks')::text`).Scan(&table); err != nil {
		return false, dbError("read customer names", err)
	}
	return table != nil, nil
}

func (s pgCustomerSource) cutoff(ctx context.Context) (time.Time, error) {
	var cutoff time.Time
	if err := s.conn.QueryRow(ctx, customerCutoffQuery, s.window).Scan(&cutoff); err != nil {
		return time.Time{}, dbError("read customer names", err)
	}
	return cutoff.UTC(), nil
}

func (s pgCustomerSource) full(ctx context.Context, cutoff time.Time, after string, add func([]customerRow)) error {
	last, read := after, 0
	pace := outputs.Pace{Every: outputs.ProgressEvery}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rows []customerRow
		var err error
		var lastPrefix string
		if last == "" {
			rows, lastPrefix, _, err = s.page(ctx, customerPageFirst, cutoff, customerPageRows)
		} else {
			rows, lastPrefix, _, err = s.page(ctx, customerPageNext, cutoff, customerPageRows, last)
		}
		if err != nil {
			return err
		}
		add(rows)
		last = lastPrefix
		read += len(rows)
		if len(rows) < customerPageRows {
			return nil
		}
		if s.log != nil && pace.Due() {
			s.log("locate: customer names: full read: %d /24s read so far", read)
		}
	}
}

func (s pgCustomerSource) since(ctx context.Context, since time.Time, add func([]customerRow)) error {
	lastPrefix, lastAt, read := "", time.Time{}, 0
	pace := outputs.Pace{Every: outputs.ProgressEvery}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rows []customerRow
		var err error
		if lastPrefix == "" {
			rows, lastPrefix, lastAt, err = s.page(ctx, customerSincePageFirst, since, customerPageRows)
		} else {
			rows, lastPrefix, lastAt, err = s.page(ctx, customerSincePageNext, since, customerPageRows, lastAt, lastPrefix)
		}
		if err != nil {
			return err
		}
		add(rows)
		read += len(rows)
		if len(rows) < customerPageRows {
			return nil
		}
		if s.log != nil && pace.Due() {
			s.log("locate: customer names: incremental read: %d /24s read so far", read)
		}
	}
}

// page runs one page query ($1 and $2 are the lower bound and the limit, then the keyset) and
// gives its rows with the prefix text and sampled_at of the last one.
func (s pgCustomerSource) page(ctx context.Context, query string, args ...any) (rows []customerRow, lastPrefix string, lastAt time.Time, err error) {
	res, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, "", time.Time{}, dbError("read customer names", err)
	}
	defer res.Close()
	for res.Next() {
		var prefix, country string
		var hosts []netip.Prefix
		var names []*string
		var at time.Time
		if err := res.Scan(&prefix, &country, &hosts, &names, &at); err != nil {
			return nil, "", time.Time{}, dbError("read customer names", err)
		}
		lastPrefix, lastAt = prefix, at
		rows = append(rows, customerRowOf(prefix, country, hosts, names, at))
	}
	if err := res.Err(); err != nil {
		return nil, "", time.Time{}, dbError("read customer names", err)
	}
	return rows, lastPrefix, lastAt, nil
}

// customerNames reads the customer names for Locate: nothing when the table is missing, else the
// saved file brought up to date (loadCustomerNets).
func (p *Pipeline) customerNames(ctx context.Context, conn *pgx.Conn) ([]customerNet, customerReadStats, error) {
	src := pgCustomerSource{conn: conn, window: customerWindow, log: p.log}
	if ok, err := src.exists(ctx); err != nil || !ok {
		return nil, customerReadStats{}, err
	}
	return loadCustomerNets(ctx, src, filepath.Join(p.dir(), customerCacheFile), p.clock(), p.log)
}

// customerLogLine is the log line of a read: counts only.
func customerLogLine(networks int, st customerReadStats) string {
	if st.Full && st.Resumed > 0 {
		return fmt.Sprintf("locate: customer names: %d /24s (full read: %s; continued after %d /24s of an earlier attempt)", networks, st.FullReason, st.Resumed)
	}
	if st.Full {
		return fmt.Sprintf("locate: customer names: %d /24s (full read: %s)", networks, st.FullReason)
	}
	return fmt.Sprintf("locate: customer names: %d /24s (%d read from Postgres, the others from the saved file)", networks, st.Read)
}

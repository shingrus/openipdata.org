package risk

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"openipdata.org/hatchet/outputs"
)

// The saved connection names (2026-12-14). `collect` read all of public.customer_name_networks
// (1.84 million /24s, growing by a few hundred thousand a day) in one statement every 6 hours; on
// 2026-12-13 that statement hit the server's statement timeout, and because the error was returned
// three hourly risk builds in a row produced no file, for a flag that is information only. Now a
// failed read never stops the build, and the file in the risk dir keeps what the read derived, so
// only the rows sampled since are read.
//
// The file holds NO PTR name and no host address: per /24 the prefix, sampled_at, the kind by words,
// the kinds the domains of its names gave, and the counts of names without a kind per domain (the
// registered domains, such as att.net, are in a table at the head). Only `collect` reads or writes
// it; it is a derived copy of the table, and a missing, damaged or old file only means a read from
// the start (never an error).
//
// Rows are read in the order of (sampled_at, prefix), pages of connPageRows. So everything up to the
// last complete page is progress whatever happens next: a read that fails saves the pages it got and
// the next run goes on from there. There is no separate full read: an empty state reads from the
// start of the window (connWindow). A saved state reads from one hour (connOverlap) before the
// newest row it has read.
//
// What the incremental read can miss: a row committed more than one hour after its own sampled_at,
// when a row sampled later has been read already. sample-names sets sampled_at = now() in short
// batches, so this does not happen in normal work; if it did, the row would wait until the file is
// deleted or its /24 is sampled again (every 180 days). The window start drops the rows the
// table's own prune deletes, so nothing deleted stays for long.
const (
	// connFileName is the saved file in the risk dir (nothing else prunes or writes there under this name).
	connFileName = "connection-names.gob.gz"
	// connFileVersion is the layout of the file AND of the classification: bump it by hand when the
	// file layout changes or when the logic of nameKind, eduDomain or rdnsrules.RegisteredDomain
	// changes (a change of the word lists is noticed by connFingerprint). Another version is "no file".
	connFileVersion = 1
	connFileMagic   = "openipdata connection names"
	// connOverlap is how far before the newest sampled_at already read the next read starts.
	connOverlap = time.Hour
	// connTmpMaxAge is the age at which a temporary file left by a killed run is removed.
	connTmpMaxAge = 6 * time.Hour
)

// connPageRows is the number of rows of one page (a variable so a test can use a small one).
var connPageRows = 20000

// connFingerprint says which classification made the file: the version, the kinds and the three
// word lists, in order.
func connFingerprint() string {
	h := sha256.New()
	fmt.Fprintf(h, "version %d\n", connFileVersion)
	fmt.Fprintf(h, "kinds %q\n", connKinds[:])
	for _, l := range [][]string{connMobileWords, connResidentialWords, connBusinessWords} {
		fmt.Fprintf(h, "words %q\n", l)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// connState is the derived copy of the table: one entry per sampled /24, strictly increasing by
// prefix, with the domain table the entries refer to.
type connState struct {
	readUntil int64 // the newest sampled_at read, Unix microseconds; 0 = nothing read
	complete  bool  // a read has reached the end of the table
	dom       connDomains
	entries   []connEntry
}

func prefixCmp(a, b netip.Prefix) int {
	if c := a.Addr().Compare(b.Addr()); c != 0 {
		return c
	}
	return cmp.Compare(a.Bits(), b.Bits())
}

// entryCmp orders by prefix, then by sampled_at, so the last of equal prefixes is the newest.
func entryCmp(a, b connEntry) int {
	if c := prefixCmp(a.prefix, b.prefix); c != 0 {
		return c
	}
	return cmp.Compare(a.at, b.at)
}

// newestPerPrefix makes entries strictly increasing by prefix; of one prefix the newest remains.
func newestPerPrefix(rows []connEntry) []connEntry {
	slices.SortFunc(rows, entryCmp)
	w := 0
	for i := range rows {
		if w > 0 && prefixCmp(rows[w-1].prefix, rows[i].prefix) == 0 {
			rows[w-1] = rows[i]
			continue
		}
		rows[w] = rows[i]
		w++
	}
	clear(rows[w:])
	return rows[:w]
}

// merge brings entries read from the table (any order; the slice is reordered) into the state in
// one pass: a read entry replaces the saved entry of its prefix unless that one is newer, a new
// prefix is inserted, and every entry sampled at or before cutoff is dropped. newest is the largest
// sampled_at the read saw (also of rows that gave no entry); readUntil becomes it, never moved back
// and never later than limit (the time of this run).
func (s *connState) merge(read []connEntry, newest, cutoff, limit int64) {
	s.readUntil = min(max(s.readUntil, newest), limit)
	read = newestPerPrefix(read)
	if len(s.entries) == 0 {
		w := 0
		for _, e := range read {
			if e.at > cutoff {
				read[w] = e
				w++
			}
		}
		clear(read[w:])
		s.entries = read[:w]
		return
	}
	saved := s.entries
	var inserts []connEntry
	w, next := 0, 0
	for _, e := range saved {
		for next < len(read) && prefixCmp(read[next].prefix, e.prefix) < 0 {
			if read[next].at > cutoff {
				inserts = append(inserts, read[next])
			}
			next++
		}
		if next < len(read) && prefixCmp(read[next].prefix, e.prefix) == 0 {
			if read[next].at >= e.at {
				e = read[next]
			}
			next++
		}
		if e.at > cutoff {
			saved[w] = e
			w++
		}
	}
	for ; next < len(read); next++ {
		if read[next].at > cutoff {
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
			if i >= 0 && prefixCmp(saved[i].prefix, inserts[j].prefix) > 0 {
				saved[k] = saved[i]
				i--
			} else {
				saved[k] = inserts[j]
				j--
			}
		}
	}
	s.entries = saved
}

// connRow is one row of the table as a page gives it.
type connRow struct {
	prefix string
	names  []string
	at     int64 // Unix microseconds
}

// connSource reads the table. Tests use a fake one.
type connSource interface {
	// exists says whether the table is there.
	exists(ctx context.Context) (bool, error)
	// since gives every row with sampled_at after since, in the order of (sampled_at, prefix), in
	// pages. A COMPLETE page is passed to add before the next one is read, so when since fails the
	// caller has all the pages before the failed one. nil means the end of the table was reached.
	since(ctx context.Context, since time.Time, add func([]connRow)) error
}

// connReader turns the pages into entries; no name is kept.
type connReader struct {
	dom    *connDomains
	read   []connEntry
	rows   int   // rows read from the table
	newest int64 // the largest sampled_at of them
}

func (r *connReader) add(rows []connRow) {
	for i := range rows {
		row := &rows[i]
		r.rows++
		r.newest = max(r.newest, row.at)
		if e, ok := connEntryOf(row.prefix, row.names, row.at, r.dom); ok {
			r.read = append(r.read, e)
		}
	}
}

// startOf is where a read starts: the overlap before readUntil, never before the cutoff.
func (s *connState) startOf(cutoff int64) int64 {
	if s.readUntil == 0 {
		return cutoff
	}
	return max(cutoff, s.readUntil-connOverlap.Microseconds())
}

// dbCode names a read failure by its Postgres error code only; the raw text could quote a value.
func dbCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "Postgres error " + pgErr.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "time budget used up"
	}
	return "no Postgres error code"
}

// The file: a gzip stream (fastest level) of gob values: one header, the domain table, then one
// value per entry, in prefix order, so the whole file is never held twice in memory. A truncated
// file fails in the gzip reader (its trailer is checked) and by the count of the header.
type connFileHeader struct {
	Magic       string
	Version     int
	Fingerprint string
	Count       int
	Domains     int
	ReadUntil   int64
	Complete    bool
}

type connFileEntry struct {
	Prefix string
	At     int64
	Kind   uint8
	Bad    bool
	NDoms  uint16
	Refs   []uint32 // pairs: domain, value
}

var errConnFile = errors.New("connection names file is not usable")

// writeConnFile saves s through a temporary file in the same dir and a rename; two runs at once
// each write their own temporary file.
func writeConnFile(path string, s *connState, now time.Time) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	removeOldConnTmp(dir, now)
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
	if err = encodeConnState(f, s); err != nil {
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

// removeOldConnTmp removes the temporary files a killed run left behind.
func removeOldConnTmp(dir string, now time.Time) {
	old, _ := filepath.Glob(filepath.Join(dir, connFileName+".*.tmp"))
	for _, name := range old {
		if fi, err := os.Stat(name); err == nil && now.Sub(fi.ModTime()) > connTmpMaxAge {
			os.Remove(name)
		}
	}
}

func encodeConnState(w io.Writer, s *connState) error {
	bw := bufio.NewWriterSize(w, 1<<20)
	gz, err := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	if err != nil {
		return err
	}
	enc := gob.NewEncoder(gz)
	// Only the domains some entry refers to are written, numbered again in order of first use.
	remap := make([]int64, len(s.dom.names))
	for i := range remap {
		remap[i] = -1
	}
	var names []string
	use := func(d uint32) uint32 {
		if remap[d] < 0 {
			remap[d] = int64(len(names))
			names = append(names, s.dom.names[d])
		}
		return uint32(remap[d])
	}
	for i := range s.entries {
		for _, r := range s.entries[i].refs {
			use(r.dom)
		}
	}
	h := connFileHeader{Magic: connFileMagic, Version: connFileVersion, Fingerprint: connFingerprint(),
		Count: len(s.entries), Domains: len(names), ReadUntil: s.readUntil, Complete: s.complete}
	if err := enc.Encode(h); err != nil {
		return err
	}
	if err := enc.Encode(names); err != nil {
		return err
	}
	// One value and its slice are reused for every entry (Encode copies what it needs at once).
	var fe connFileEntry
	for i := range s.entries {
		e := &s.entries[i]
		fe.Prefix, fe.At, fe.Kind, fe.Bad, fe.NDoms = e.prefix.String(), e.at, e.kind, e.bad, e.nDoms
		fe.Refs = fe.Refs[:0]
		for _, r := range e.refs {
			fe.Refs = append(fe.Refs, uint32(remap[r.dom]), r.v)
		}
		if err := enc.Encode(&fe); err != nil {
			return err
		}
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return bw.Flush()
}

// readConnFile reads the saved file. A missing file gives an error wrapping fs.ErrNotExist; any
// other problem (another magic, version or fingerprint, a bad entry, entries not in order, a
// truncated or damaged stream) gives errConnFile, which holds no content of the file.
func readConnFile(path string) (*connState, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return decodeConnState(f)
}

func decodeConnState(r io.Reader) (s *connState, err error) {
	defer func() {
		if recover() != nil {
			s, err = nil, errConnFile
		}
	}()
	gz, err := gzip.NewReader(bufio.NewReaderSize(r, 1<<20))
	if err != nil {
		return nil, errConnFile
	}
	defer gz.Close()
	dec := gob.NewDecoder(bufio.NewReaderSize(gz, 1<<20))
	var h connFileHeader
	if err := dec.Decode(&h); err != nil || h.Magic != connFileMagic || h.Version != connFileVersion ||
		h.Fingerprint != connFingerprint() || h.Count < 0 || h.Domains < 0 || h.ReadUntil < 0 {
		return nil, errConnFile
	}
	var names []string
	if err := dec.Decode(&names); err != nil {
		return nil, errConnFile
	}
	if len(names) != h.Domains {
		return nil, errConnFile
	}
	s = &connState{readUntil: h.ReadUntil, complete: h.Complete}
	s.dom = connDomains{names: names, ids: make(map[string]uint32, len(names))}
	for i, n := range names {
		if _, dup := s.dom.ids[n]; dup || n == "" {
			return nil, errConnFile
		}
		s.dom.ids[n] = uint32(i)
	}
	// The count is only a check: a damaged one must not size a huge slice. The room of 1/16 on top
	// lets the next merges insert new /24s without a new slice.
	s.entries = make([]connEntry, 0, min(h.Count, 1<<22)+min(h.Count, 1<<22)/16+1024)
	for i := 0; i < h.Count; i++ {
		var fe connFileEntry
		if err := dec.Decode(&fe); err != nil {
			return nil, errConnFile
		}
		e, ok := entryOfFile(&fe, h.Domains)
		if !ok {
			return nil, errConnFile
		}
		if n := len(s.entries); n > 0 && prefixCmp(s.entries[n-1].prefix, e.prefix) >= 0 {
			return nil, errConnFile
		}
		s.entries = append(s.entries, e)
	}
	// No value may follow, and reading to the end checks the gzip trailer.
	var extra connFileEntry
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errConnFile
	}
	return s, nil
}

// entryOfFile checks and converts one entry of the file.
func entryOfFile(fe *connFileEntry, domains int) (connEntry, bool) {
	p, err := netip.ParsePrefix(fe.Prefix)
	if err != nil || int(fe.Kind) >= len(connKinds) || len(fe.Refs)%2 != 0 || int(fe.NDoms)*2 > len(fe.Refs) {
		return connEntry{}, false
	}
	// bad and the prefix must agree, and a bad entry has nothing else.
	if fe.Bad == validConnPrefix(p) || (fe.Bad && (fe.Kind != 0 || len(fe.Refs) > 0)) {
		return connEntry{}, false
	}
	// Names without a kind are kept only for a /24 that has no kind.
	if fe.Kind != 0 && len(fe.Refs) != int(fe.NDoms)*2 {
		return connEntry{}, false
	}
	e := connEntry{prefix: p, at: fe.At, nDoms: fe.NDoms, kind: fe.Kind, bad: fe.Bad}
	if len(fe.Refs) > 0 {
		e.refs = make([]connRef, len(fe.Refs)/2)
		for i := range e.refs {
			d, v := fe.Refs[2*i], fe.Refs[2*i+1]
			if int(d) >= domains || v == 0 || (i < int(fe.NDoms) && int(v) >= len(connKinds)) {
				return connEntry{}, false
			}
			e.refs[i] = connRef{d, v}
		}
	}
	return e, true
}

// loadConnState reads the saved file; none that can be used gives an empty state (never an error).
func loadConnState(path string, log func(format string, args ...any)) *connState {
	s, err := readConnFile(path)
	switch {
	case err == nil:
		return s
	case errors.Is(err, os.ErrNotExist):
		log("collect: connection: no saved file, the read starts from the beginning")
	default:
		log("collect: connection: the saved file cannot be used, the read starts from the beginning")
	}
	return &connState{}
}

// pgConnSource reads the table from Postgres in pages of connPageRows.
type pgConnSource struct {
	conn *pgx.Conn
	// log gets a progress line at most once a minute (counts only); nil logs nothing.
	log func(format string, args ...any)
}

func (s pgConnSource) exists(ctx context.Context) (bool, error) {
	var table *string
	if err := s.conn.QueryRow(ctx, `SELECT to_regclass('public.customer_name_networks')::text`).Scan(&table); err != nil {
		return false, err
	}
	return table != nil, nil
}

// connPageFirst and connPageNext read one page, in the order of (sampled_at, prefix): a range of
// customer_name_networks_sampled_at_idx, and the keyset is the last row's (sampled_at, prefix).
// ORDER BY c.sampled_at, c.prefix, qualified: the output column is prefix::text, and a bare name in
// ORDER BY means that column, which sorts as text, not as addresses.
const (
	connPageFirst = `SELECT c.prefix::text, c.names, c.sampled_at FROM public.customer_name_networks c
	WHERE c.sampled_at > $1 ORDER BY c.sampled_at, c.prefix LIMIT $2`
	connPageNext = `SELECT c.prefix::text, c.names, c.sampled_at FROM public.customer_name_networks c
	WHERE c.sampled_at > $1 AND (c.sampled_at, c.prefix) > ($3, $4::text::cidr) ORDER BY c.sampled_at, c.prefix LIMIT $2`
)

func (s pgConnSource) since(ctx context.Context, since time.Time, add func([]connRow)) error {
	var lastPrefix string
	var lastAt time.Time
	read := 0
	pace := outputs.Pace{Every: outputs.ProgressEvery}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rows []connRow
		var err error
		if lastPrefix == "" {
			rows, lastPrefix, lastAt, err = s.page(ctx, connPageFirst, since, connPageRows)
		} else {
			rows, lastPrefix, lastAt, err = s.page(ctx, connPageNext, since, connPageRows, lastAt, lastPrefix)
		}
		if err != nil {
			return err
		}
		add(rows)
		read += len(rows)
		if len(rows) < connPageRows {
			return nil
		}
		if s.log != nil && pace.Due() {
			s.log("collect: connection: %d /24s read so far", read)
		}
	}
}

// page runs one page query ($1 and $2 are the lower bound and the limit, then the keyset) and gives
// its rows with the prefix text and sampled_at of the last one. A NULL name is left out.
func (s pgConnSource) page(ctx context.Context, query string, args ...any) (rows []connRow, lastPrefix string, lastAt time.Time, err error) {
	res, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	defer res.Close()
	for res.Next() {
		var prefix string
		var names []*string
		var at time.Time
		if err := res.Scan(&prefix, &names, &at); err != nil {
			return nil, "", time.Time{}, err
		}
		lastPrefix, lastAt = prefix, at
		row := connRow{prefix: prefix, at: at.UnixMicro(), names: make([]string, 0, len(names))}
		for _, n := range names {
			if n != nil {
				row.names = append(row.names, *n)
			}
		}
		rows = append(rows, row)
	}
	if err := res.Err(); err != nil {
		return nil, "", time.Time{}, err
	}
	return rows, lastPrefix, lastAt, nil
}

package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// scanRef is the pre-pass as it was before the files were read concurrently: one goroutine, the
// files in order, then the holders file.
func scanRef(layers []string, holders string, index geoNames, cleaner *cityCleaner, wantFull, wantRegions bool) (layerScan, error) {
	scan := layerScan{full: fullWanted{}}
	if wantRegions {
		scan.regions = newRegionScan()
	}
	for _, layer := range layers {
		err := readLayerRegions(layer, func(_ int, prefix, code, region, city string) {
			code = strings.ToUpper(strings.TrimSpace(code))
			code, _ = territoryOf(code, city)
			if !validCountries[code] {
				return
			}
			if _, err := parseGeoPrefix(prefix); err != nil {
				return
			}
			if cleaner != nil {
				city, _ = cleaner.clean(code, city)
			}
			if city = cleanCity(city); city == "" {
				return
			}
			if wantRegions {
				if r := isoRegionCode(code, region); r != "" {
					scan.regions.add(code, r, geoNamesKey(code, city))
				}
			}
			if wantFull {
				if _, ok := index.place(code, city); !ok {
					scan.full[geoNamesKey(code, city)]++
				}
			}
		})
		if err != nil {
			return scan, fmt.Errorf("%s: %w", layer, err)
		}
	}
	if holders != "" && wantFull {
		err := readLayerRegions(holders, func(_ int, _, code, _, city string) {
			code = strings.ToUpper(strings.TrimSpace(code))
			if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
				return
			}
			if city = cleanCity(city); city == "" {
				return
			}
			if _, ok := index.place(code, city); !ok {
				scan.full[geoNamesKey(code, city)] += 0
			}
		})
		if err != nil {
			return scan, fmt.Errorf("%s: %w", holders, err)
		}
	}
	return scan, nil
}

// scanFiles writes n layer files of rows each, and a holders file; the cities repeat across the
// files (so the merge adds counts and votes), some need the cleanup, some are unplaced.
func scanFiles(t *testing.T, dir string, n, rows int) ([]string, string) {
	t.Helper()
	countries := []string{"PE", "GB", "DE", "FR", "CN", "us", "XX"}
	regions := []string{"", "DE-SN", "DE-BY", "FR-IDF", "GB-SCT", "CN-GD", "bad", "DE-TOOLONG"}
	cities := []string{"Lima", "Edinburgh", "LIMA (PE)", "Edinburgh/Leith", "Hong Kong", "Macao", " ", "x<y"}
	var layers []string
	for f := 0; f < n; f++ {
		var b strings.Builder
		b.WriteString("prefix,country,region,city,source\n")
		for i := 0; i < rows; i++ {
			k := f*rows + i
			city := cities[(k*7+f)%len(cities)]
			if k%3 == 0 {
				city = fmt.Sprintf("Place%d", (k*31+f)%(rows/2+1)) // unplaced, repeated within and across files
			}
			fmt.Fprintf(&b, "%d.%d.%d.0/24,%s,%s,%s,x\n", 10+f, (i>>8)&255, i&255, countries[(k*5+f)%len(countries)], regions[(k*3+f)%len(regions)], city)
			if k%97 == 0 {
				b.WriteString("not-a-prefix,GB,,Lima,x\n")
				b.WriteString("1.2.3.0/24\n") // a short row
			}
		}
		layers = append(layers, writeFile(t, filepath.Join(dir, fmt.Sprintf("%02d-layer.csv.gz", f)), b.String()))
	}
	var h strings.Builder
	h.WriteString("prefix,country,region,city,source\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&h, "20.0.%d.0/24,GB,,Holder%d,x\n", i, i%50)
	}
	return layers, writeFile(t, filepath.Join(dir, "holders.csv.gz"), h.String())
}

func TestScanLayersWorkersAgree(t *testing.T) {
	dir := t.TempDir()
	index, folded := fullMainIndex(t, dir)
	layers, holders := scanFiles(t, dir, 9, 1500)
	for _, mode := range []struct{ full, regions bool }{{true, true}, {true, false}, {false, true}} {
		for _, withCleaner := range []bool{true, false} {
			var cleaner *cityCleaner
			if withCleaner {
				cleaner = &cityCleaner{index: index, folded: folded}
			}
			want, err := scanRef(layers, holders, index, cleaner, mode.full, mode.regions)
			if err != nil {
				t.Fatal(err)
			}
			if mode.regions && len(want.regions.votes) == 0 || mode.full && len(want.full) < 100 {
				t.Fatalf("the test data collect too little: %d region codes, %d names", len(want.regions.votes), len(want.full))
			}
			for _, workers := range []int{1, 3, 8, 64} {
				for run := 0; run < 2; run++ {
					got, err := scanLayersN(layers, holders, index, cleaner, mode.full, mode.regions, workers)
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got.full, want.full) {
						t.Fatalf("full names differ (workers %d, mode %+v, cleaner %v)", workers, mode, withCleaner)
					}
					if mode.regions {
						a, b := got.regions, want.regions
						// The merged scan lists its names in the order of the files; so does the reference.
						if !reflect.DeepEqual(a.ids, b.ids) || !reflect.DeepEqual(a.names, b.names) || !reflect.DeepEqual(a.votes, b.votes) {
							t.Fatalf("region votes differ (workers %d, mode %+v, cleaner %v)", workers, mode, withCleaner)
						}
					} else if got.regions != nil {
						t.Fatal("regions collected without being asked")
					}
				}
			}
		}
	}
}

func TestScanLayersFirstErrorByFileOrder(t *testing.T) {
	dir := t.TempDir()
	index, folded := fullMainIndex(t, dir)
	layers, holders := scanFiles(t, dir, 6, 200)
	bad := slicesWith(layers, 4, filepath.Join(dir, "missing-b.csv.gz"))
	bad = slicesWith(bad, 2, filepath.Join(dir, "missing-a.csv.gz"))
	for _, workers := range []int{1, 4, 8} {
		_, err := scanLayersN(bad, holders, index, &cityCleaner{index: index, folded: folded}, true, true, workers)
		if err == nil || !strings.Contains(err.Error(), "missing-a.csv.gz") || strings.Contains(err.Error(), "missing-b") {
			t.Errorf("workers %d: %v", workers, err)
		}
	}
	// The holders file is read last: its error shows only when every layer was fine.
	_, err := scanLayersN(layers, filepath.Join(dir, "missing-h.csv.gz"), index, nil, true, false, 4)
	if err == nil || !strings.Contains(err.Error(), "missing-h.csv.gz") {
		t.Errorf("holders: %v", err)
	}
	// Without the full list the holders file is not read at all.
	if _, err := scanLayersN(layers, filepath.Join(dir, "missing-h.csv.gz"), index, nil, false, true, 4); err != nil {
		t.Errorf("holders read without -geonames-all: %v", err)
	}
}

func slicesWith(in []string, at int, v string) []string {
	out := append([]string(nil), in...)
	out[at] = v
	return out
}

// chunky gives its data a few bytes at a time and then its error.
type chunky struct {
	data []byte
	step int
	err  error
}

func (c *chunky) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, c.err
	}
	n := min(len(p), c.step, len(c.data))
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func TestAheadReader(t *testing.T) {
	data := make([]byte, 100000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	boom := errors.New("boom")
	for _, size := range []int{1, 7, 4096, 99999, 100000, 100001, 1 << 20} {
		for _, depth := range []int{1, 2, 5} {
			for _, end := range []error{io.EOF, boom, io.ErrUnexpectedEOF} {
				a := newAheadReader(&chunky{append([]byte(nil), data...), 333, end}, size, depth)
				got, err := io.ReadAll(a)
				a.Close()
				wantErr := end
				if end == io.EOF {
					wantErr = nil
				}
				if !bytes.Equal(got, data) || !errors.Is(err, wantErr) && !(wantErr == nil && err == nil) {
					t.Fatalf("size %d depth %d end %v: %d bytes, error %v", size, depth, end, len(got), err)
				}
			}
		}
	}
	// Closed before the data is used up: no deadlock, no leaked goroutine blocks the close.
	for i := 0; i < 50; i++ {
		a := newAheadReader(&chunky{append([]byte(nil), data...), 1000, io.EOF}, 512, 2)
		buf := make([]byte, 10)
		if i%2 == 0 {
			if _, err := a.Read(buf); err != nil {
				t.Fatal(err)
			}
		}
		a.Close()
	}
	// A cut gzip stream is still an error after the bytes that came before it.
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	zw.Write(data)
	zw.Close()
	cut := gzBuf.Bytes()[:gzBuf.Len()-20]
	zr, err := gzip.NewReader(bytes.NewReader(cut))
	if err != nil {
		t.Fatal(err)
	}
	a := newAheadReader(zr, 64, 3)
	_, err = io.ReadAll(a)
	a.Close()
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut gzip: %v", err)
	}
}

// TestScanFullListThroughAheadReader checks the full-list pass against the same lines read in
// one piece and in tiny pieces: the candidates (and so the places) are the same.
func TestScanFullListThroughAheadReader(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20000; i++ {
		name := fmt.Sprintf("Town%d", i%700)
		b.WriteString(allLine(fmt.Sprint(1000+i), name, fmt.Sprintf("Alt%d,Žilina%d", i%50, i%9), fmt.Sprintf("%d.5", i%60), fmt.Sprintf("%d.5", i%90), "P", "PPL", "GB", fmt.Sprint(i%1000)))
	}
	text := b.String()
	wanted := fullWanted{}
	for i := 0; i < 700; i += 3 {
		wanted[fmt.Sprintf("GB|town%d", i)]++
	}
	wanted["GB|alt7"]++
	wanted["GB|zilina3"]++
	want, err := scanFullList(strings.NewReader(text), wanted)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 100 {
		t.Fatalf("only %d keys found", len(want))
	}
	got, err := scanFullList(&chunky{[]byte(text), 1000, io.EOF}, wanted)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("chunked read differs: %v", err)
	}
	p1, a1 := resolveFull(want)
	p2, a2 := resolveFull(got)
	if !reflect.DeepEqual(p1, p2) || a1 != a2 {
		t.Error("resolved places differ")
	}
}

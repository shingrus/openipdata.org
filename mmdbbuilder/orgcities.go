package main

// The organisation city guess (mmdbbuilder geo -org-cities): rung 81 of the ladder in
// fallback.go, the first of the ASN rungs.
//
// The city is cleaned and placed like a holder city (-holders): the build's name cleaner
// (cityclean.go, with -geonames) first, then the GeoNames index, whose main list the full list
// (-geonames-all) has already extended with the names of this file (orgWanted, called by
// applyCityPlacing).
//
// The file is another workflow's output (a gzipped CSV, header asn,country,city,region, one
// row per ASN: the PeeringDB organisation's own city), so every row is untrusted. An IPv4
// part with a country and no city whose (ASN, country) has a placed organisation city in the
// same country gets that city. A part of any other group goes on to the other rungs.

import (
	"bufio"
	"compress/gzip"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// orgCitySource is the city_source of the cities rung 81 writes. A city from it is a guess.
const orgCitySource = "81-org-city"

const (
	// orgMaxBytes caps the decompressed bytes read.
	orgMaxBytes = 256 << 20
)

// orgMaxRows caps the data rows read, bad rows included (PeeringDB has a few tens of thousands
// of networks). Rows past the cap are not read and are not an error. A variable so a test can
// lower it.
var orgMaxRows = 1_000_000

// orgCitiesFile is the -org-cities path ("" for none). Like anycastFile it is set once by
// runGeo, so the build functions keep their signatures.
var orgCitiesFile string

// orgCities is what readOrgCities found.
type orgCities struct {
	cities map[groupKey]spelled // the placed city of each (ASN, country); the last row wins
	rows   int                  // data rows read
	// Rows left out, by reason (never the values): not a row, no ASN, no country, no
	// plain-text city, a city GeoNames does not place (or no GeoNames).
	badRow, badASN, badCountry, noCity, unplaced int
	capped                                       bool // the file has more rows than orgMaxRows; the rest was not read
}

// skipped is the number of rows left out.
func (o orgCities) skipped() int { return o.badRow + o.badASN + o.badCountry + o.noCity + o.unplaced }

// reasons is the line that tells why rows were left out ("" when none were).
func (o orgCities) reasons() string {
	if o.skipped() == 0 && !o.capped {
		return ""
	}
	line := fmt.Sprintf("org-city: skipped: %d bad rows, %d bad ASNs, %d bad countries, %d without a city, %d not placed",
		o.badRow, o.badASN, o.badCountry, o.noCity, o.unplaced)
	if o.capped {
		line += ", stopped at the row cap"
	}
	return line
}

// walkOrg reads the file and calls visit for each row with a valid ASN and country and the raw
// city and region columns. It counts the rows, and the bad rows by reason (into res), and stops
// at orgMaxRows rows (parse errors count), setting res.capped. A file that cannot be read or has
// no usable header is an error; no usable row is not.
func walkOrg(path string, res *orgCities, visit func(asn uint32, code, city, region string)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(bufio.NewReader(f))
	if err != nil {
		return err
	}
	defer gz.Close()
	r := csv.NewReader(io.LimitReader(gz, orgMaxBytes))
	r.FieldsPerRecord = -1
	r.ReuseRecord = true
	header, err := r.Read()
	if err != nil {
		return fmt.Errorf("read header: %w", err)
	}
	col := map[string]int{}
	for i, name := range header {
		col[strings.TrimSpace(name)] = i
	}
	asnCol, ok1 := col["asn"]
	countryCol, ok2 := col["country"]
	cityCol, ok3 := col["city"]
	if !ok1 || !ok2 || !ok3 {
		return errors.New("header lacks asn, country, or city")
	}
	regionCol, hasRegion := col["region"]
	for {
		rec, err := r.Read()
		if err == io.EOF {
			return nil
		}
		var parseErr *csv.ParseError
		if err != nil && !errors.As(err, &parseErr) {
			return err
		}
		if res.rows >= orgMaxRows {
			res.capped = true
			return nil
		}
		res.rows++
		if err != nil || len(rec) <= max(asnCol, countryCol, cityCol) {
			res.badRow++
			continue
		}
		asn, err := strconv.ParseUint(strings.TrimSpace(rec[asnCol]), 10, 32)
		if err != nil || asn == 0 {
			res.badASN++
			continue
		}
		code := strings.ToUpper(strings.TrimSpace(rec[countryCol]))
		if !validCountries[code] {
			res.badCountry++
			continue
		}
		region := ""
		if hasRegion && len(rec) > regionCol {
			region = strings.ToUpper(strings.TrimSpace(rec[regionCol]))
			// Only a US state (two letters) is a region of the file.
			if code != "US" || len(region) != 2 || region[0] < 'A' || region[0] > 'Z' || region[1] < 'A' || region[1] > 'Z' {
				region = ""
			}
		}
		visit(uint32(asn), code, rec[cityCol], region)
	}
}

// orgCityOf is the city of a row as the build gives a layer row's: the cleaner (nil: none) and
// then cleanCity. "" is no plain-text city.
func orgCityOf(cleaner *cityCleaner, code, city string) string {
	if cleaner != nil {
		city, _ = cleaner.clean(code, city)
	}
	return cleanCity(city)
}

// readOrgCities reads the file. The city is cleaned as a layer row's is (the cleaner, with
// -geonames, then cleanCity) and placed in its country (and, for the US, its state) with the
// GeoNames index, which may hold full-list places; without an index nothing is placed. A file
// that cannot be read or has no usable header is an error; no usable row is not, and neither is
// a file past the row cap (the rows read are kept and res.capped is set).
func readOrgCities(path string, index geoNames, cleaner *cityCleaner) (orgCities, error) {
	res := orgCities{cities: map[groupKey]spelled{}}
	err := walkOrg(path, &res, func(asn uint32, code, rawCity, region string) {
		city := orgCityOf(cleaner, code, rawCity)
		if city == "" {
			res.noCity++
			return
		}
		if index == nil {
			res.unplaced++
			return
		}
		_, usedRegion, ok := index.placeIn(code, region, city)
		if !ok {
			res.unplaced++
			return
		}
		res.cities[groupKey{asn, code}] = spelled{city, usedRegion}
	})
	return res, err
}

// orgWanted adds to wanted the cities of the file that the main index does not place (the names
// the full list may place), cleaned as readOrgCities cleans them. Like a holders row such a name
// counts 0 rows. The reader's caps hold; the rows left out are counted by readOrgCities later.
func orgWanted(path string, index geoNames, cleaner *cityCleaner, wanted fullWanted) error {
	var res orgCities
	return walkOrg(path, &res, func(_ uint32, code, rawCity, _ string) {
		if city := orgCityOf(cleaner, code, rawCity); city != "" {
			if _, ok := index.place(code, city); !ok {
				wanted[geoNamesKey(code, city)] += 0
			}
		}
	})
}

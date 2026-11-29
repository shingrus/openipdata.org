package main

// Helpers shared by the MMDB builds.

import (
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

func newWriter(dbType, description string) (*mmdbwriter.Tree, error) {
	return newWriterDesc(dbType, map[string]string{"en": description})
}

// newWriterDesc is newWriter with a whole description map (extra metadata keys).
func newWriterDesc(dbType string, description map[string]string) (*mmdbwriter.Tree, error) {
	return mmdbwriter.New(mmdbwriter.Options{
		DatabaseType:            dbType,
		Description:             description,
		RecordSize:              28,
		IPVersion:               6,
		IncludeReservedNetworks: true,
		DisableIPv4Aliasing:     true,
	})
}

func setString(m mmdbtype.Map, key, val string) {
	if val == "" {
		return
	}
	m[mmdbtype.String(key)] = mmdbtype.String(val)
}

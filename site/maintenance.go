package main

// The one secret of every endpoint the worker calls on the site
// (MAINTENANCE_TOKEN) and the on/off settings of the features behind it.

import (
	"crypto/sha256"
	"log"
	"time"
)

// maintenance holds the settings of the worker-facing features.
type maintenance struct {
	Token    string // MAINTENANCE_TOKEN
	OldToken string // HONEYPOT_TOKEN, the old name of Token; read only when Token is empty
	Honeypot bool   // HONEYPOT
	Fixes    bool   // FIXES
}

// validMaintenanceToken says the token is a usable secret: long enough, printable, no blank.
func validMaintenanceToken(v string) bool {
	if len(v) < hpMinToken || len(v) > hpMaxToken {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] <= ' ' || v[i] > '~' {
			return false
		}
	}
	return true
}

// useMaintenance turns the honeypot and the location reports on or off. Both
// need a valid token; the reports also need Redis. Both compare a bearer
// against the same token hash. The token is never logged.
func (s *server) useMaintenance(m maintenance) {
	s.hp, s.fx = nil, nil
	name, token := "MAINTENANCE_TOKEN", m.Token
	if token == "" && m.OldToken != "" {
		name, token = "HONEYPOT_TOKEN", m.OldToken
		log.Printf("HONEYPOT_TOKEN is the old name of MAINTENANCE_TOKEN: rename it in the env file")
	}
	if token == "" {
		return
	}
	if !validMaintenanceToken(token) {
		log.Printf("%s is not %d to %d printable characters without blanks: no honeypot, no location reports", name, hpMinToken, hpMaxToken)
		return
	}
	hash := sha256.Sum256([]byte(token))
	if m.Honeypot {
		s.hp = &honeypot{token: hash, now: s.now, m: map[string]*hpEntry{}, done: make(chan struct{})}
	}
	if m.Fixes {
		if s.redis == nil {
			log.Printf("FIXES is on but there is no Redis: no location reports")
			return
		}
		s.fx = &fixes{token: hash, now: func() time.Time { return s.now() }, reps: map[string]*fxRep{}, done: make(chan struct{})}
	}
}

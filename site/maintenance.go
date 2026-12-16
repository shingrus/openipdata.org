package main

// The one secret of every endpoint the worker calls on the site
// (MAINTENANCE_TOKEN) and the on/off settings of the features behind it.

import (
	"crypto/sha256"
	"fmt"
	"log"
	"strings"
	"time"
)

// maintenance holds the settings of the worker-facing features.
type maintenance struct {
	Token            string // MAINTENANCE_TOKEN
	OldToken         string // HONEYPOT_TOKEN, the old name of Token; read only when Token is empty
	Honeypot         bool   // HONEYPOT
	HoneypotExplicit bool   // HONEYPOT was set to on (not just the default)
	Fixes            bool   // FIXES
}

// maintenanceFromEnv reads the settings. A bad HONEYPOT or FIXES value never
// stops the start (a restart of the live instance would loop and the updater
// would mark a good build bad): one log line names the variable, never the
// value, and the feature is OFF (a mistyped "Off" must never switch a
// recording feature on). A leftover FIXES_TOKEN is only reported.
func maintenanceFromEnv(getenv func(string) string) maintenance {
	m := maintenance{Token: getenv("MAINTENANCE_TOKEN"), OldToken: getenv("HONEYPOT_TOKEN")}
	if getenv("FIXES_TOKEN") != "" {
		log.Printf("FIXES_TOKEN is no longer read: remove it (the location reports use MAINTENANCE_TOKEN and FIXES=on)")
	}
	var err error
	if m.Honeypot, err = onOff(getenv("HONEYPOT"), true); err != nil {
		log.Printf("HONEYPOT is not on or off: honeypot off")
		m.Honeypot = false
	} else {
		m.HoneypotExplicit = getenv("HONEYPOT") == "on"
	}
	if m.Fixes, err = onOff(getenv("FIXES"), false); err != nil {
		log.Printf("FIXES is not on or off: location reports off")
		m.Fixes = false
	}
	return m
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
	switch {
	case token == "" && m.OldToken != "":
		name, token = "HONEYPOT_TOKEN", m.OldToken
		log.Printf("HONEYPOT_TOKEN is the old name of MAINTENANCE_TOKEN: rename it in the env file")
	case token != "" && m.OldToken != "":
		// never a fallback when MAINTENANCE_TOKEN is set, even invalid: the old
		// secret must not keep opening the endpoints after a rotation
		log.Printf("HONEYPOT_TOKEN is ignored (MAINTENANCE_TOKEN is set): remove it")
	}
	if token == "" {
		if m.Fixes {
			log.Printf("FIXES is on but MAINTENANCE_TOKEN is empty: no location reports")
		}
		if m.HoneypotExplicit {
			log.Printf("HONEYPOT is on but MAINTENANCE_TOKEN is empty: no honeypot")
		}
		return
	}
	if !validMaintenanceToken(token) {
		var off []string
		if m.HoneypotExplicit {
			off = append(off, "no honeypot")
		}
		if m.Fixes {
			off = append(off, "no location reports")
		}
		msg := fmt.Sprintf("%s is not %d to %d printable characters without blanks", name, hpMinToken, hpMaxToken)
		if len(off) > 0 {
			msg += ": " + strings.Join(off, ", ")
		}
		log.Print(msg)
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

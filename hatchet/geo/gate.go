package geo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// ErrGate means the new database scores clearly worse than the last published
// one. Retrying cannot help; a run with force_publish skips the gate.
var ErrGate = errors.New("publish gate")

// The publish gate compares these scores with the last published row and
// refuses a drop of more than the score's maxDrop points. They are the ones that
// do not depend on how complete the reference databases are. The city limit is
// tighter: over about 100 published builds (21 Nov to 28 Dec 2026) the largest
// fall between two of them was 0.59, so 1.0 would have stopped none of them.
// The Atlas city score needs GeoNames: without it the score is absent and not
// checked. A build that lost an expired layer can fall further (without the four
// M-Lab files: 65.93 to 63.95) and is then refused until the file is renewed or
// a run with force_publish.
var gatedMetrics = []struct {
	name    string
	maxDrop float64
}{
	{"atlas_country_pct", 2.0},
	{"atlas_city_pct", 1.0},
	{"holdout_country_pct", 2.0},
}

// gateDecision returns an ErrGate error if a gated score present in both
// previous and current fell by more than its limit.
func gateDecision(previous, current map[string]float64) error {
	var drops []string
	for _, m := range gatedMetrics {
		before, hadBefore := previous[m.name]
		now, hasNow := current[m.name]
		// The scores have two decimals: round, so that exactly the limit passes.
		if hadBefore && hasNow && math.Round((before-now)*100)/100 > m.maxDrop {
			drops = append(drops, fmt.Sprintf("%s fell from %.2f to %.2f (limit %.1f)", m.name, before, now, m.maxDrop))
		}
	}
	if len(drops) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s, below the last published database; check the build, then run once with force_publish", ErrGate, strings.Join(drops, ", "))
}

// withSkippedLayers adds the layers the build went without to a gate error: an
// expired optional file is the most likely cause of a drop. Other errors, and a
// build with every layer, are returned unchanged.
func withSkippedLayers(err error, layers []string) error {
	if !errors.Is(err, ErrGate) || len(layers) == 0 {
		return err
	}
	return fmt.Errorf("%w; layers missing from this build: %s", err, strings.Join(layers, ", "))
}

// connect opens a Postgres connection with public.geo_eval in place. It runs
// EnsureGeoEval, not Ensure: the other tables are only read here, and Ensure
// would take the writers' table locks.
func (p *Pipeline) connect(ctx context.Context) (*pgx.Conn, error) {
	if p.PGSQL == "" {
		return nil, errors.New("PGSQL is not set")
	}
	conn, err := pgx.Connect(ctx, p.PGSQL)
	if err != nil {
		return nil, fmt.Errorf("connect to Postgres: %w", schema.HideDSN(err))
	}
	if err := schema.EnsureGeoEval(ctx, conn); err != nil {
		conn.Close(ctx)
		return nil, err
	}
	return conn, nil
}

// CheckGate compares ev with the latest published scores in public.geo_eval.
// With no published row there is no baseline and the check passes.
func (p *Pipeline) CheckGate(ctx context.Context, ev EvalOutput) error {
	conn, err := p.connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var raw []byte
	err = conn.QueryRow(ctx, `SELECT metrics FROM public.geo_eval WHERE published ORDER BY run_at DESC, id DESC LIMIT 1`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		p.log("publish: gate passed, no published baseline yet")
		return nil
	}
	if err != nil {
		return err
	}
	var previous map[string]float64
	if err := json.Unmarshal(raw, &previous); err != nil {
		return fmt.Errorf("last published scores: %w", err)
	}
	if err := gateDecision(previous, ev.Metrics); err != nil {
		return err
	}
	p.log("publish: gate passed")
	return nil
}

// markPublished flags a row of public.geo_eval as published.
func (p *Pipeline) markPublished(ctx context.Context, id int64) error {
	conn, err := p.connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	tag, err := conn.Exec(ctx, `UPDATE public.geo_eval SET published = true WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("public.geo_eval row %d not found", id)
	}
	return nil
}

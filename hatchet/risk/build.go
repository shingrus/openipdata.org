package risk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"openipdata.org/hatchet/outputs"
)

// ErrNoInput is returned when the collect task has not written the input file. Only another
// collect run fixes it, so the task does not retry.
var ErrNoInput = errors.New("risk-input.csv.gz is missing")

// BuildOutput is the task output: counts only.
type BuildOutput struct {
	Bytes                 int64 `json:"bytes"`
	Rows                  int   `json:"rows,omitempty"`
	HostingPrefixes       int   `json:"hosting_prefixes,omitempty"`
	TorAddresses          int   `json:"tor_addresses,omitempty"`
	TorExits              int   `json:"tor_exits,omitempty"`
	VPNPrefixes           int   `json:"vpn_prefixes,omitempty"`
	BotnetAddresses       int   `json:"botnet_addresses,omitempty"`
	AttackerAddresses     int   `json:"attacker_addresses,omitempty"`
	AbuseAddresses        int   `json:"abuse_addresses,omitempty"`
	SpamAddresses         int   `json:"spam_addresses,omitempty"`
	ProxyAddresses        int   `json:"proxy_addresses,omitempty"`
	RelayPrefixes         int   `json:"relay_prefixes,omitempty"`
	ConnectionPrefixes    int   `json:"connection_prefixes,omitempty"`
	CloudPrefixes         int   `json:"cloud_prefixes,omitempty"`
	BotPrefixes           int   `json:"bot_prefixes,omitempty"`
	ScannerPrefixes       int   `json:"scanner_prefixes,omitempty"`
	UnannouncedSeedBlocks int   `json:"unannounced_seed_blocks,omitempty"`
	NetworkTypePrefixes   int   `json:"network_type_prefixes,omitempty"`
	NetworkTypeNetworks   int   `json:"network_type_networks,omitempty"` // networks listed in the file's metadata (network_types)
	Skipped               int   `json:"skipped,omitempty"`
}

func (p *Pipeline) outRoot() string { return filepath.Join(p.DataDir, "out", "risk") }

// builderLine is the one line "mmdbbuilder risk" prints on stdout.
var builderLine = regexp.MustCompile(`(?m)^wrote \S+ \((\d+) rows, (\d+) hosting prefixes, (\d+) tor addresses, (\d+) exits, (\d+) vpn prefixes, (\d+) relay prefixes, (\d+) botnet addresses, (\d+) attacker addresses, (\d+) abuse addresses, (\d+) connection prefixes, (\d+) cloud prefixes, (\d+) bot prefixes, (\d+) scanner prefixes, (\d+) unannounced seed blocks, (\d+) skipped\)\s*$`)

// spamLine is the extra line the builder prints after the summary when it wrote spam rows (a
// line of its own, so the summary stays the one the older workers parse).
var spamLine = regexp.MustCompile(`(?m)^spam: (\d+) addresses\s*$`)

// proxyLine is the extra line the builder prints after the summary when it wrote proxy rows (a
// line of its own, like spamLine).
var proxyLine = regexp.MustCompile(`(?m)^proxy: (\d+) addresses\s*$`)

// networkTypesLine is the extra line the builder prints when network rows had a type (isp,
// business, education, government or gateway), also a line of its own.
var networkTypesLine = regexp.MustCompile(`(?m)^network types: (\d+) prefixes\s*$`)

// networkTypeListLine is the extra line the builder prints when the input had a "#network-types"
// line, also a line of its own (an older builder prints none).
var networkTypeListLine = regexp.MustCompile(`(?m)^network types: (\d+) networks\s*$`)

// parseBuilderLine reads the numbers of the builder's stdout line; ok is false for any other text.
func parseBuilderLine(stdout string) (out BuildOutput, ok bool) {
	m := builderLine.FindStringSubmatch(stdout)
	if m == nil {
		return out, false
	}
	n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
	out.Rows, out.HostingPrefixes, out.TorAddresses, out.TorExits, out.VPNPrefixes, out.RelayPrefixes, out.BotnetAddresses, out.AttackerAddresses, out.AbuseAddresses, out.ConnectionPrefixes, out.CloudPrefixes, out.BotPrefixes, out.ScannerPrefixes, out.UnannouncedSeedBlocks, out.Skipped = n(1), n(2), n(3), n(4), n(5), n(6), n(7), n(8), n(9), n(10), n(11), n(12), n(13), n(14), n(15)
	if sm := spamLine.FindStringSubmatch(stdout); sm != nil {
		out.SpamAddresses, _ = strconv.Atoi(sm[1])
	}
	if pm := proxyLine.FindStringSubmatch(stdout); pm != nil {
		out.ProxyAddresses, _ = strconv.Atoi(pm[1])
	}
	if nm := networkTypesLine.FindStringSubmatch(stdout); nm != nil {
		out.NetworkTypePrefixes, _ = strconv.Atoi(nm[1])
	}
	if nm := networkTypeListLine.FindStringSubmatch(stdout); nm != nil {
		out.NetworkTypeNetworks, _ = strconv.Atoi(nm[1])
	}
	return out, true
}

// BuildMMDB runs "mmdbbuilder risk" on the input file; the MMDB goes to out/risk/<date>/ip2risk.mmdb.
func (p *Pipeline) BuildMMDB(ctx context.Context) (BuildOutput, error) {
	var out BuildOutput
	if p.MMDBBuilder == "" {
		return out, errors.New("mmdbbuilder binary not found next to the worker")
	}
	if _, err := os.Stat(p.inputPath()); err != nil {
		if os.IsNotExist(err) {
			return out, ErrNoInput
		}
		return out, err
	}
	dir := filepath.Join(p.outRoot(), p.now().UTC().Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return out, err
	}
	final := filepath.Join(dir, "ip2risk.mmdb")

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, p.MMDBBuilder, "risk", "-in", p.inputPath(), "-out", final)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return out, fmt.Errorf("mmdbbuilder: %w: %s", err, outputs.LastLines(stderr.String(), 5))
	}
	p.log("build-mmdb: %s", strings.TrimSpace(stdout.String()))
	if parsed, ok := parseBuilderLine(stdout.String()); ok {
		out = parsed
	}
	out.Bytes = outputs.FileSize(final)
	outputs.Prune(p.outRoot(), keepOutputDir)
	return out, nil
}

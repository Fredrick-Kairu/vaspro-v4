package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

// runMessaging is `vaspro messaging shadow` (task 7.14, OQ-33): compare a
// copy of v3's traffic with what v4 would decide, reading files only. No
// database, bus or engine is touched, and nothing is sent.
func runMessaging(args []string) int {
	if len(args) == 0 || args[0] != "shadow" {
		usage()
		return 2
	}
	fs := flag.NewFlagSet("messaging shadow", flag.ContinueOnError)
	in := fs.String("in", "", "v3 records, one JSON object a line (see docs/runbooks/messaging-shadow.md)")
	out := fs.String("out", "", "a directory for summary.txt and differences.csv")
	packsDir := fs.String("packs", "packs", "the country packs")
	if err := fs.Parse(args[1:]); err != nil || *in == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: vaspro messaging shadow -in v3.jsonl -out dir [-packs packs]")
		return 2
	}
	sum, err := shadow(*in, *out, *packsDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "vaspro:", err)
		return 1
	}
	fmt.Print(sum.String())
	if sum.Unexplained > 0 {
		return 3 // differences to fix or accept
	}
	return 0
}

// shadow runs the comparison with KE's rules (the routes are Kenya's).
func shadow(inPath, outDir, packsDir string) (app.ShadowSummary, error) {
	inputs, err := shadowInputs(packsDir)
	if err != nil {
		return app.ShadowSummary{}, err
	}
	src, err := os.Open(inPath) //nolint:gosec // an operator's file
	if err != nil {
		return app.ShadowSummary{}, err
	}
	defer func() { _ = src.Close() }()
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return app.ShadowSummary{}, err
	}
	diffs, err := os.Create(filepath.Join(outDir, "differences.csv")) //nolint:gosec // the operator's directory
	if err != nil {
		return app.ShadowSummary{}, err
	}
	sum, err := app.RunShadow(src, inputs, diffs)
	if cerr := diffs.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return sum, err
	}
	return sum, os.WriteFile(filepath.Join(outDir, "summary.txt"), []byte(sum.String()), 0o600)
}

func shadowInputs(packsDir string) (domain.ShadowInputs, error) {
	ke, err := packs.Load(filepath.Join(packsDir, "schema.json"), filepath.Join(packsDir, "ke", "pack.yaml"))
	if err != nil {
		return domain.ShadowInputs{}, err
	}
	if ke.SMS == nil {
		return domain.ShadowInputs{}, errors.New("the KE pack has no sms block")
	}
	rate, err := standardSMSRate(ke)
	if err != nil {
		return domain.ShadowInputs{}, err
	}
	routes, err := routing.KE()
	if err != nil {
		return domain.ShadowInputs{}, err
	}
	zone, err := time.LoadLocation(ke.SendWindows.Promotional.Timezone)
	if err != nil {
		return domain.ShadowInputs{}, err
	}
	return domain.ShadowInputs{
		Senders: ke.SMS.SenderIDs, Routes: routes, Rate: rate,
		Window:     domain.SendWindow{Start: ke.SendWindows.Promotional.Start, End: ke.SendWindows.Promotional.End},
		WindowZone: zone, V3Zone: zone, // v3 writes its times in Nairobi's
	}, nil
}

// standardSMSRate is the pack's latest SMS card for every operator and
// variant: what a client without its own card pays a segment.
func standardSMSRate(p *packs.Pack) (decimal.Decimal, error) {
	var best *packs.RateCard
	for i, c := range p.RateCards {
		if c.Service == "sms" && c.Operator == "" && c.Variant == "" && (best == nil || c.EffectiveFrom.After(best.EffectiveFrom)) {
			best = &p.RateCards[i]
		}
	}
	if best == nil {
		return decimal.Zero, errors.New("the KE pack has no standard SMS rate card")
	}
	return decimal.NewFromString(best.TokensPerEvent)
}

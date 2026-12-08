package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
)

func runBilling(args []string) int {
	if len(args) == 0 || args[0] != "etims-init" {
		billingUsage()
		return 2
	}
	return etimsInit(args[1:], os.Stdout, os.Stderr)
}

func billingUsage() {
	_, _ = fmt.Fprintln(os.Stderr, "usage: vaspro billing etims-init -by <staff email> -country KE -tin <KRA PIN> -branch 00 -serial <device serial>")
	_, _ = fmt.Fprintln(os.Stderr, "  Initialises VASPRO's eTIMS device with KRA (task 9.10a) and stores KRA's communication key, sealed.")
	_, _ = fmt.Fprintln(os.Stderr, "  Reads BILLING_DATABASE_URL, BILLING_IDENTITY_GRPC_ADDR, BILLING_ETIMS_BASE_URL, BILLING_ETIMS_KMS_KEY")
	_, _ = fmt.Fprintln(os.Stderr, "  and BILLING_PACKS_DIR (default packs). Initialising again keeps the device's invoice numbers.")
}

func etimsInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("etims-init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	by := fs.String("by", "", "the staff member's email (required)")
	country := fs.String("country", "", "the country, e.g. KE (required)")
	tin := fs.String("tin", "", "VASPRO's KRA PIN (required)")
	branch := fs.String("branch", "00", "the branch ID KRA gave")
	serial := fs.String("serial", "", "the device serial KRA registered (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *by == "" || *country == "" || *tin == "" || *serial == "" || fs.NArg() != 0 {
		billingUsage()
		return 2
	}
	need := map[string]string{}
	for _, name := range []string{"BILLING_DATABASE_URL", "BILLING_IDENTITY_GRPC_ADDR", "BILLING_ETIMS_BASE_URL", "BILLING_ETIMS_KMS_KEY"} {
		if need[name] = os.Getenv(name); need[name] == "" {
			_, _ = fmt.Fprintf(stderr, "vaspro: %s is required\n", name)
			return 1
		}
	}
	dir := os.Getenv("BILLING_PACKS_DIR")
	if dir == "" {
		dir = "packs"
	}
	ctx := context.Background()
	loaded, err := billing.LoadPacks(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "vaspro:", err)
		return 1
	}
	kms, err := billing.ETIMSKMS(need["BILLING_ETIMS_KMS_KEY"])
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "vaspro:", err)
		return 1
	}
	oscu, err := billing.ETIMSAdapter(need["BILLING_ETIMS_BASE_URL"], 30*time.Second, loaded)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "vaspro:", err)
		return 1
	}
	pool, err := db.NewPool(ctx, need["BILLING_DATABASE_URL"])
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "vaspro: connecting to the database:", err)
		return 1
	}
	defer pool.Close()
	identity, err := adapters.DialIdentity(need["BILLING_IDENTITY_GRPC_ADDR"])
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "vaspro:", err)
		return 1
	}
	defer func() { _ = identity.Close() }()
	svc := app.New(app.Deps{Pool: pool, Clock: clock.Real{}, Packs: loaded, Identity: identity, ETIMS: oscu, KMS: kms})
	if err := svc.InitETIMSDevice(ctx, *by, *country, *tin, *branch, *serial); err != nil {
		_, _ = fmt.Fprintln(stderr, "vaspro: initialising the eTIMS device:", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "ok   %s's eTIMS device %s (branch %s) initialised\n", *country, *serial, *branch)
	return 0
}

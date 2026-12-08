// Command vaspro is VASPRO's operational CLI: packs validate and
// identity rotate-signing-key today, more expected to join over time —
// hence the plain dispatch below rather than a framework.
package main

import (
	"fmt"
	"os"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}

	switch args[0] {
	case "packs":
		return runPacks(args[1:])
	case "identity":
		return runIdentity(args[1:])
	case "payments":
		return runPayments(args[1:])
	case "messaging":
		return runMessaging(args[1:])
	case "billing":
		return runBilling(args[1:])
	default:
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: vaspro packs validate [pack.yaml ...]")
	fmt.Fprintln(os.Stderr, "       vaspro identity rotate-signing-key | grant-staff | revoke-staff | grant-finance-lead | revoke-finance-lead")
	fmt.Fprintln(os.Stderr, "       vaspro payments add-rail-account | set-rail-credential | verify-rail-account")
	fmt.Fprintln(os.Stderr, "       vaspro messaging shadow -in v3.jsonl -out dir [-packs packs]")
	fmt.Fprintln(os.Stderr, "       vaspro billing etims-init -by <staff email> -country KE -tin <KRA PIN> -branch 00 -serial <device serial>")
}

func runPacks(args []string) int {
	if len(args) == 0 || args[0] != "validate" {
		usage()
		return 2
	}

	packPaths := args[1:]
	if len(packPaths) == 0 {
		found, err := discoverPacks(".")
		if err != nil {
			fmt.Fprintln(os.Stderr, "vaspro:", err)
			return 1
		}
		packPaths = found
	}
	if len(packPaths) == 0 {
		fmt.Fprintln(os.Stderr, "vaspro: no packs found under packs/*/pack.yaml")
		return 1
	}

	if packsValidate(os.Stdout, defaultSchemaPath, packPaths) {
		return 0
	}
	return 1
}

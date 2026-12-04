// Command relsign prints the release public key or signs SHA256SUMS.txt using internal/relsign.
//
//	go run ./scripts/relsign pubkey
//	go run ./scripts/relsign sign -in dist/SHA256SUMS.txt -out dist/SHA256SUMS.txt.sig
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/crueber/weave/internal/relsign"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr *os.File) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: relsign <pubkey|sign> [flags]")
		return 2
	}
	switch args[0] {
	case "pubkey":
		fs := flag.NewFlagSet("pubkey", flag.ContinueOnError)
		fs.SetOutput(stderr)
		keyEnv := fs.String("key-env", "RELEASE_SIGNING_KEY", "env var holding base64 ed25519 seed")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		seed := strings.TrimSpace(os.Getenv(*keyEnv))
		if seed == "" {
			fmt.Fprintln(stdout, relsign.PublicKey)
			return 0
		}
		pub, err := relsign.PublicFromSeed(seed)
		if err != nil {
			fmt.Fprintf(stderr, "relsign pubkey: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, pub)
		return 0
	case "sign":
		fs := flag.NewFlagSet("sign", flag.ContinueOnError)
		fs.SetOutput(stderr)
		keyEnv := fs.String("key-env", "RELEASE_SIGNING_KEY", "env var holding base64 ed25519 seed")
		in := fs.String("in", "", "input file to sign")
		out := fs.String("out", "", "signature output file")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if *in == "" || *out == "" {
			fmt.Fprintln(stderr, "relsign sign: -in and -out are required")
			return 2
		}
		seed := strings.TrimSpace(os.Getenv(*keyEnv))
		if seed == "" {
			fmt.Fprintf(stderr, "relsign sign: %s is empty\n", *keyEnv)
			return 1
		}
		data, err := os.ReadFile(*in)
		if err != nil {
			fmt.Fprintf(stderr, "relsign sign: %v\n", err)
			return 1
		}
		sig, err := relsign.Sign(seed, data)
		if err != nil {
			fmt.Fprintf(stderr, "relsign sign: %v\n", err)
			return 1
		}
		if err := os.WriteFile(*out, []byte(sig+"\n"), 0o644); err != nil {
			fmt.Fprintf(stderr, "relsign sign: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "relsign: unknown subcommand %q\n", args[0])
		return 2
	}
}

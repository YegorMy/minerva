// Command minerva-g3 runs the G3 cal answer harness, slice 1: index, retrieve, preflight, plan.
package main

import (
	"context"
	"errors"
	"io"
	"os"

	_ "aluna/minerva/experiments/g3/suite"
)

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return errors.New("not implemented")
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
}

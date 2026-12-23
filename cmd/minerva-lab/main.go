// Command minerva-lab hosts experiments without adding them to the product binary.
package main

import (
	"os"

	"github.com/YegorMy/minerva/experiments/cli"
)

func main() { os.Exit(cli.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }

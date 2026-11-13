package main

import (
	"aluna/minerva/experiments/cli/e1"
	"os"
)

func main() { os.Exit(e1.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }

package main

import (
	"aluna/minerva/experiments/cli/g3"
	"os"
)

func main() { os.Exit(g3.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }

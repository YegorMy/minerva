package main

import (
	"aluna/minerva/experiments/cli/eval"
	"os"
)

func main() { os.Exit(eval.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }

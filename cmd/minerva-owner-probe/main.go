package main

import (
	"aluna/minerva/experiments/cli/ownerprobe"
	"os"
)

func main() { os.Exit(ownerprobe.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }

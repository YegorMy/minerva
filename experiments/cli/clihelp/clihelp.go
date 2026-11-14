// Package clihelp holds the help-flag check shared by the laboratory commands.
package clihelp

// Is reports whether a is the -h or --help flag.
func Is(a string) bool { return a == "-h" || a == "--help" }

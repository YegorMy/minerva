package main

import (
	"errors"

	"aluna/minerva/runner"
)

// profileFromSettings derives the runner profile of an answerer settings file without a key
// and without any network call. Tests may replace it.
var profileFromSettings = func(settings []byte) (runner.Profile, error) {
	return runner.Profile{}, errors.New("not implemented")
}

// newAnswerBackend builds the live generator for run/resume. Tests replace it with a fake.
var newAnswerBackend = func(settings []byte, allowHosted bool) (runner.Backend, error) {
	return nil, errors.New("not implemented")
}

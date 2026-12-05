package model

import (
	"errors"
	"strings"
	"testing"
)

func TestSurfaceCardsRequestLimits(t *testing.T) {
	req := SurfaceCardsRequest{
		SpaceID: "owner", ConversationID: "turns", Text: strings.Repeat("я", 2048),
		Seeds: make([]string, 10), Exclude: make([]string, 100),
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("at limits: %v", err)
	}
	for name, change := range map[string]func(*SurfaceCardsRequest){
		"context selectors": func(r *SurfaceCardsRequest) { r.Context = "Home"; r.ContextIDs = []string{"a"} },
		"space":             func(r *SurfaceCardsRequest) { r.SpaceID = "" },
		"conversation":      func(r *SurfaceCardsRequest) { r.ConversationID = "" },
		"text bytes":        func(r *SurfaceCardsRequest) { r.Text += "a" },
		"utf8":              func(r *SurfaceCardsRequest) { r.Text = string([]byte{0xff}) },
		"seeds":             func(r *SurfaceCardsRequest) { r.Seeds = append(r.Seeds, "extra") },
		"exclude":           func(r *SurfaceCardsRequest) { r.Exclude = append(r.Exclude, "extra") },
		"items":             func(r *SurfaceCardsRequest) { r.MaxItems = -1 },
		"bytes":             func(r *SurfaceCardsRequest) { r.MaxBytes = -1 },
	} {
		r := req
		change(&r)
		if !errors.Is(r.Validate(), ErrInvalid) {
			t.Errorf("accepted invalid %s", name)
		}
	}
}

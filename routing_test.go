package main

import (
	"reflect"
	"slices"
	"testing"
)

func TestRouteCandidates(t *testing.T) {
	targets := []Target{
		{Provider: "a", Model: "stream", Tier: 2, Endpoints: []string{"messages"}},
		{Provider: "b", Model: "same", Tier: 2},
		{Provider: "a", Model: "free1"},
		{Provider: "a", Model: "free2"},
		{Provider: "a", Model: "same", Tier: 1},
		{Provider: "b", Model: "next", Tier: 2},
		{Provider: "b", Model: "free3"},
		{Provider: "a", Model: "last", Tier: 2},
	}
	before := slices.Clone(targets)
	for _, tc := range []struct {
		model, path string
		want        []string
	}{
		{"auto", chat, []string{"a/free1", "b/free3", "a/free2", "a/same", "b/same", "a/last", "b/next"}},
		{"quality", chat, []string{"b/same", "a/last", "b/next", "a/same"}},
		{"free", chat, []string{"a/free1", "a/free2", "b/free3"}},
		{"same", chat, []string{"a/same", "b/same"}},
		{"b/same", chat, []string{"b/same"}},
		{"auto", "messages", []string{"a/stream"}},
		{"auto", "responses", nil},
	} {
		var got []string
		for _, target := range routeCandidates(targets, tc.model, tc.path, nil) {
			got = append(got, target.Provider+"/"+target.Model)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s %s: got %v, want %v", tc.model, tc.path, got, tc.want)
		}
		if !reflect.DeepEqual(before, targets) {
			t.Fatal("changed catalog order")
		}
	}
}

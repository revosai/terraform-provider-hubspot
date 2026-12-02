// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"math/rand"
	"reflect"
	"strconv"
	"testing"
)

func TestMembershipDiff(t *testing.T) {
	t.Parallel()
	add, remove := membershipDiff([]string{"3", "10", "2"}, []string{"10", "1", "11"})
	if !reflect.DeepEqual(add, []string{"2", "3"}) || !reflect.DeepEqual(remove, []string{"1", "11"}) {
		t.Fatalf("add=%v remove=%v", add, remove)
	}
	if add, remove := membershipDiff(nil, nil); len(add)+len(remove) != 0 {
		t.Fatalf("empty diff: add=%v remove=%v", add, remove)
	}
}

// TestMembershipDiffApplies is a property test: applying the diff to current
// always yields exactly want.
func TestMembershipDiffApplies(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(7))
	randSet := func() []string {
		var out []string
		for i := 0; i < 20; i++ {
			if rng.Intn(2) == 0 {
				out = append(out, strconv.Itoa(i))
			}
		}
		return out
	}
	for i := 0; i < 500; i++ {
		want, current := randSet(), randSet()
		add, remove := membershipDiff(want, current)
		result := map[string]bool{}
		for _, id := range current {
			result[id] = true
		}
		for _, id := range remove {
			delete(result, id)
		}
		for _, id := range add {
			result[id] = true
		}
		got := make([]string, 0, len(result))
		for id := range result {
			got = append(got, id)
		}
		if !sameIDs(got, want) {
			t.Fatalf("want=%v current=%v add=%v remove=%v got=%v", want, current, add, remove, got)
		}
	}
}

func TestChunkIDs(t *testing.T) {
	t.Parallel()
	ids := []string{"1", "2", "3", "4", "5"}
	if got := chunkIDs(ids, 2); !reflect.DeepEqual(got, [][]string{{"1", "2"}, {"3", "4"}, {"5"}}) {
		t.Fatalf("chunkIDs = %v", got)
	}
	if got := chunkIDs(nil, 2); got != nil {
		t.Fatalf("chunkIDs(nil) = %v", got)
	}
	if got := chunkIDs(ids[:2], 2); !reflect.DeepEqual(got, [][]string{{"1", "2"}}) {
		t.Fatalf("exact chunk = %v", got)
	}
}

func TestSortRecordIDsNumeric(t *testing.T) {
	t.Parallel()
	got := sortRecordIDs([]string{"100", "9", "1000000000001", "20"})
	if !reflect.DeepEqual(got, []string{"9", "20", "100", "1000000000001"}) {
		t.Fatalf("sortRecordIDs = %v", got)
	}
}

package scripts_test

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The release workflow runs shards 0 to N-1 of one N, so together its
// mutation jobs run every entry test-mutations runs.
func TestReleaseRunsEveryMutationShard(t *testing.T) {
	workflow, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	matrix := regexp.MustCompile(`(?m)^\s+shard: \[([0-9, ]+)\]\n\s+shards: \[([0-9]+)\]$`).FindStringSubmatch(string(workflow))
	if matrix == nil {
		t.Fatal("release.yml has no mutation shard matrix")
	}
	count, err := strconv.Atoi(matrix[2])
	if err != nil || count < 1 {
		t.Fatalf("shard count %q", matrix[2])
	}
	var want []string
	for index := range count {
		want = append(want, strconv.Itoa(index))
	}
	if got := strings.Split(strings.ReplaceAll(matrix[1], " ", ""), ","); !slices.Equal(got, want) {
		t.Fatalf("release.yml runs shards %q of %d, want %q", got, count, want)
	}
	if !strings.Contains(string(workflow), `make test-mutation-shard MUTATION_SHARD="${{ matrix.shard }}/${{ matrix.shards }}" || exit 1`) {
		t.Fatal("the mutation jobs do not run make test-mutation-shard with their shard")
	}
}

// Part 0 of the race tests runs with make check; the race jobs run the rest.
func TestReleaseRunsEveryRacePart(t *testing.T) {
	raw, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	matrix := regexp.MustCompile(`(?m)^\s+part: \[([0-9, ]+)\]\n\s+parts: \[([0-9]+)\]$`).FindStringSubmatch(workflow)
	first := regexp.MustCompile(`(?m)^\s+RACE_SHARD: 0/([0-9]+)$`).FindStringSubmatch(workflow)
	if matrix == nil || first == nil || first[1] != matrix[2] {
		t.Fatalf("the race parts do not agree: %q and %q", first, matrix)
	}
	count, err := strconv.Atoi(matrix[2])
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for part := 1; part < count; part++ {
		want = append(want, strconv.Itoa(part))
	}
	if matrix[1] != strings.Join(want, ", ") {
		t.Fatalf("the race jobs run parts %s of %d, want %q", matrix[1], count, want)
	}
	if !strings.Contains(workflow, `make test-race RACE_SHARD="${{ matrix.part }}/${{ matrix.parts }}" || exit 1`) {
		t.Fatal("the race jobs do not run their part")
	}
	// A new machine has no modules, and the race tool comes from one of them.
	_, job, _ := strings.Cut(workflow, "\n  race:\n")
	steps, _, _ := strings.Cut(job, "make test-race")
	if !strings.Contains(steps, "run: go mod download || exit 1") {
		t.Fatal("the race jobs do not download the modules first")
	}
}

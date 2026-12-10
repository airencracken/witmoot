package scripts_test

import (
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func mutationShard(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"mutation-shard.sh"}, args...)...)
	out, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		return string(out), exit.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(out), 0
}

// Shards 0/N to N-1/N together list every table exactly once, in order
// within each shard.
func TestMutationShardsPartitionTheTables(t *testing.T) {
	tables := []string{"a.json", "b.json", "c.json", "d.json", "e.json", "f.json", "g.json"}
	for count := 1; count <= len(tables); count++ {
		var listed []string
		for index := range count {
			out, status := mutationShard(t, append([]string{strconv.Itoa(index) + "/" + strconv.Itoa(count)}, tables...)...)
			if status != 0 {
				t.Fatalf("shard %d/%d exited %d", index, count, status)
			}
			part := strings.Fields(out)
			if !slices.IsSorted(part) {
				t.Errorf("shard %d/%d is out of order: %q", index, count, part)
			}
			listed = append(listed, part...)
		}
		slices.Sort(listed)
		if !slices.Equal(listed, tables) {
			t.Errorf("%d shards list %q, want %q", count, listed, tables)
		}
	}
}

// A malformed shard, or one with nothing in it, fails instead of quietly
// running no mutations.
func TestMutationShardRefusesAdversarialShards(t *testing.T) {
	for _, shard := range []string{"1/1", "2/1", "-1/2", "1", "/", "/2", "1/", "a/b", "0/0", "00/2", "0/02",
		"0/2/3", " 0/2", "0/2 ", "0x1/2", "١/2", "1/100", "$(id)/2", "*/2", ""} {
		if out, status := mutationShard(t, shard, "a.json", "b.json"); status != 2 || out != "" {
			t.Errorf("shard %q: status %d, output %q; want status 2 and no tables", shard, status, out)
		}
	}
	if out, status := mutationShard(t, "2/3", "a.json", "b.json"); status != 1 || out != "" {
		t.Errorf("an empty shard: status %d, output %q; want status 1", status, out)
	}
	if out, status := mutationShard(t, "0/1"); status != 1 || out != "" {
		t.Errorf("no tables: status %d, output %q; want status 1", status, out)
	}
}

// The release workflow runs shards 0 to N-1 of one N, so together its
// mutation jobs run every table test-mutations runs.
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

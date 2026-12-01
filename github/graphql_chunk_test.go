package github

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// prNumbersIn pulls the PR numbers a batched query asks for, in order, so a
// stub server can answer with exactly the aliases that query used.
var prNumberRE = regexp.MustCompile(`pullRequest\(number: (\d+)\)`)

func prNumbersIn(query string) []int {
	var out []int
	for _, m := range prNumberRE.FindAllStringSubmatch(query, -1) {
		n, _ := strconv.Atoi(m[1])
		out = append(out, n)
	}
	return out
}

// chunkStub answers any batched PR query with one alias per PR it asked for.
// It records the PR numbers of every request so a test can see how the batch
// was split. Chunks whose first PR number is in fail504 get GitHub's gateway
// timeout instead.
type chunkStub struct {
	mu      sync.Mutex
	batches [][]int
	fail504 map[int]bool
	// remaining is handed out one per request, so a test can tell which
	// chunk's rateLimit survived the merge.
	remaining []int
}

func (s *chunkStub) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		dec, _ := io.ReadAll(r.Body)
		// The query is JSON-escaped inside the request body; the numbers
		// survive escaping, so match against the raw body.
		nums := prNumbersIn(string(dec))

		s.mu.Lock()
		s.batches = append(s.batches, nums)
		idx := len(s.batches) - 1
		fail := len(nums) > 0 && s.fail504[nums[0]]
		rem := 5000
		if idx < len(s.remaining) {
			rem = s.remaining[idx]
		}
		s.mu.Unlock()

		if fail {
			w.WriteHeader(http.StatusGatewayTimeout)
			w.Write([]byte("<html><title>Unicorn! &middot; GitHub</title></html>"))
			return
		}

		var aliases []string
		for i, n := range nums {
			aliases = append(aliases, fmt.Sprintf(
				`"pr%d": {"pullRequest": {"number": %d, "state": "OPEN", "title": "PR %d", "updatedAt": "2024-01-01T00:00:00Z", "reviews": {"nodes": []}, "comments": {"nodes": []}, "reviewThreads": {"nodes": []}, "commits": {"totalCount": 0, "nodes": []}}}`,
				i, n, n))
		}
		aliases = append(aliases, fmt.Sprintf(`"rateLimit": {"remaining": %d, "limit": 5000}`, rem))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data": {%s}}`, strings.Join(aliases, ","))
	}
}

func refs(numbers ...int) []PRRef {
	var out []PRRef
	for _, n := range numbers {
		out = append(out, PRRef{Owner: "o", Repo: "r", Number: n})
	}
	return out
}

func gotNumbers(prs []PRData) []int {
	var out []int
	for _, p := range prs {
		out = append(out, p.Number)
	}
	return out
}

// TestFetchPRsSplitsIntoChunks is the core of the 504 fix: a single query for
// every subscribed PR crosses GitHub's ~10s GraphQL execution ceiling once the
// list grows, so the batch is split into fixed-size chunks, each its own
// request. All PRs still come back, in the order they were asked for.
func TestFetchPRsSplitsIntoChunks(t *testing.T) {
	stub := &chunkStub{}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	want := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	got, _, err := FetchPRs("tok", refs(want...), srv.URL)
	if err != nil {
		t.Fatalf("FetchPRs: %v", err)
	}

	if len(stub.batches) != 3 {
		t.Fatalf("12 PRs at chunk size %d should take 3 requests, got %d: %v",
			prChunkSize, len(stub.batches), stub.batches)
	}
	for i, b := range stub.batches {
		if len(b) > prChunkSize {
			t.Errorf("batch %d carried %d PRs, over the %d chunk size", i, len(b), prChunkSize)
		}
	}
	if fmt.Sprint(gotNumbers(got)) != fmt.Sprint(want) {
		t.Errorf("PRs = %v, want %v", gotNumbers(got), want)
	}
}

// TestFetchPRsSurvivesOneFailedChunk: a 504 used to discard every PR in the
// poll because they shared one request. With chunking, a failed chunk costs
// only its own PRs.
func TestFetchPRsSurvivesOneFailedChunk(t *testing.T) {
	stub := &chunkStub{fail504: map[int]bool{1: true}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	got, _, err := FetchPRs("tok", refs(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12), srv.URL)
	if err != nil {
		t.Fatalf("one failed chunk must not fail the batch: %v", err)
	}
	if want := []int{6, 7, 8, 9, 10, 11, 12}; fmt.Sprint(gotNumbers(got)) != fmt.Sprint(want) {
		t.Errorf("PRs = %v, want %v (the surviving chunks)", gotNumbers(got), want)
	}
}

// TestFetchPRsFailsWhenEveryChunkFails keeps the poller's error path alive:
// a total outage must still be reported, not reported as an empty success.
func TestFetchPRsFailsWhenEveryChunkFails(t *testing.T) {
	stub := &chunkStub{fail504: map[int]bool{1: true, 6: true, 11: true}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	_, _, err := FetchPRs("tok", refs(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12), srv.URL)
	if err == nil {
		t.Fatal("every chunk failed; expected an error")
	}
	if !strings.Contains(err.Error(), "504") {
		t.Errorf("error should carry GitHub's status, got %v", err)
	}
}

// TestFetchPRsReportsLowestRateLimit: with several requests per poll, the
// rate limit worth reporting is the smallest remaining any chunk saw.
func TestFetchPRsReportsLowestRateLimit(t *testing.T) {
	stub := &chunkStub{remaining: []int{4900, 4100, 4700}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	_, rl, err := FetchPRs("tok", refs(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12), srv.URL)
	if err != nil {
		t.Fatalf("FetchPRs: %v", err)
	}
	if rl == nil {
		t.Fatal("rate limit missing")
	}
	if rl.Remaining != 4100 {
		t.Errorf("Remaining = %d, want 4100 (the lowest any chunk saw)", rl.Remaining)
	}
}

// TestBatchedPRQueryFetchesRollupOnlyForHeadCommit: the check rollup is the
// expensive half of the query, and only the head commit's rollup is ever read
// (parsePRNode takes the last node). Asking for it on all ten commits cost
// roughly half the query's execution time for data nothing consumed.
func TestBatchedPRQueryFetchesRollupOnlyForHeadCommit(t *testing.T) {
	q := buildBatchedPRQuery(refs(1, 2))

	if n := strings.Count(q, "statusCheckRollup"); n != 2 {
		t.Errorf("statusCheckRollup appears %d times for 2 PRs, want 1 each", n)
	}
	if !strings.Contains(q, "commits(last: 10)") {
		t.Error("the commit list must still cover recent commits, for new-commit events")
	}
	if !strings.Contains(q, "headChecks: commits(last: 1)") {
		t.Error("the rollup must hang off its own head-commit selection")
	}
}

// TestParseGraphQLResponseReadsChecksFromHeadChecks pins the other half of
// that split: checks come from the headChecks alias, while Commits.Recent
// still carries the full commit list.
func TestParseGraphQLResponseReadsChecksFromHeadChecks(t *testing.T) {
	raw := `{
		"pr0": {"pullRequest": {
			"number": 7, "state": "OPEN", "title": "T", "updatedAt": "2024-01-01T00:00:00Z",
			"reviews": {"nodes": []}, "comments": {"nodes": []}, "reviewThreads": {"nodes": []},
			"commits": {"totalCount": 2, "nodes": [
				{"commit": {"oid": "aaa", "committedDate": "2024-01-01T00:00:00Z", "messageHeadline": "one"}},
				{"commit": {"oid": "bbb", "committedDate": "2024-01-02T00:00:00Z", "messageHeadline": "two"}}
			]},
			"headChecks": {"nodes": [
				{"commit": {"oid": "bbb", "statusCheckRollup": {"contexts": {
					"totalCount": 1,
					"pageInfo": {"hasNextPage": false, "endCursor": ""},
					"nodes": [{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS", "completedAt": "2024-01-02T01:00:00Z"}]
				}}}}
			]}
		}},
		"rateLimit": {"remaining": 5000, "limit": 5000}
	}`

	got, _, err := parseGraphQLResponse([]byte(raw), refs(7))
	if err != nil {
		t.Fatalf("parseGraphQLResponse: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d PRs, want 1", len(got))
	}
	if n := len(got[0].Commits.Recent); n != 2 {
		t.Errorf("Commits.Recent = %d, want 2", n)
	}
	if got[0].Commits.LatestSHA != "bbb" {
		t.Errorf("LatestSHA = %q, want bbb", got[0].Commits.LatestSHA)
	}
	if len(got[0].CheckRuns) != 1 || got[0].CheckRuns[0].Name != "build" {
		t.Fatalf("CheckRuns = %+v, want one named build", got[0].CheckRuns)
	}
	if got[0].CheckRunsTotalCount != 1 {
		t.Errorf("CheckRunsTotalCount = %d, want 1", got[0].CheckRunsTotalCount)
	}
}

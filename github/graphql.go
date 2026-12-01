package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// PRRef identifies a GitHub pull request.
type PRRef struct {
	Owner  string
	Repo   string
	Number int
}

// PRData contains pull request data from GitHub GraphQL API.
type PRData struct {
	Number     int
	Owner      string
	Repo       string
	State      string
	Title      string
	Author     string
	AuthorType string
	AuthorID   string // decimal databaseId; "" when unknown
	// MergedBy* identify who merged the PR; empty unless it is merged.
	MergedBy     string
	MergedByType string
	MergedByID   string
	CreatedAt    string
	UpdatedAt    string
	// LastEditedAt is when the PR's description (body) was last edited
	// (RFC3339); "" if it never was.
	LastEditedAt string
	// ReviewDecision is GitHub's own review decision (APPROVED,
	// CHANGES_REQUESTED or REVIEW_REQUIRED), set by the repo's review
	// requirements; "" when the repo has none.
	ReviewDecision string
	// Mergeable is GitHub's MERGEABLE, CONFLICTING or UNKNOWN (UNKNOWN while
	// it is still computing).
	Mergeable string
	// HeadRefName and BaseRefName are the PR's head and base branch names.
	// HeadRepoOwner and HeadRepoName identify the head repository; both are
	// empty when GitHub reports headRepository: null (a deleted fork).
	HeadRefName         string
	BaseRefName         string
	HeadRepoOwner       string
	HeadRepoName        string
	Reviews             []Review
	Comments            []Comment
	ReviewComments      []ReviewComment
	Commits             CommitInfo
	CheckRuns           []CheckRun
	StatusContexts      []StatusContext
	CheckRunsTotalCount int
	CheckRunsHasMore    bool
	CheckRunsEndCursor  string
	// RequestedReviewerIDs are the decimal databaseIds of users whose review
	// is currently requested; teams are ignored.
	RequestedReviewerIDs []string
}

// Review represents a PR review.
type Review struct {
	Author      string
	AuthorType  string
	AuthorID    string // decimal databaseId; "" when unknown
	State       string
	SubmittedAt string
	Body        string
}

// Comment represents a PR issue comment.
type Comment struct {
	Author     string
	AuthorType string
	AuthorID   string // decimal databaseId; "" when unknown
	CreatedAt  string
	Body       string
}

// ReviewComment represents a PR review comment (inline comment on code).
type ReviewComment struct {
	DatabaseID int64 // GitHub comment databaseId; 0 when unknown
	Author     string
	AuthorType string
	AuthorID   string // decimal databaseId; "" when unknown
	CreatedAt  string
	Path       string
	Body       string
}

// CommitEntry represents a single commit.
type CommitEntry struct {
	SHA             string
	Date            string
	MessageHeadline string
	// AuthorLogin and AuthorID are the commit author's linked GitHub user;
	// both "" when the commit isn't linked to an account.
	AuthorLogin string
	AuthorID    string
}

// CommitInfo contains commit count, latest SHA, and recent commits.
type CommitInfo struct {
	TotalCount int
	LatestSHA  string
	LatestDate string
	Recent     []CommitEntry
}

// CheckRun represents a check run status.
type CheckRun struct {
	Name        string
	Status      string
	Conclusion  string
	CompletedAt string
}

// StatusContext represents a commit status context in the PR's
// statusCheckRollup (GraphQL __typename "StatusContext"), as opposed to a
// CheckRun. Gated workflows triggered via workflow_run (e.g. odh-dashboard's
// "Cypress E2E Tests") and external CI systems (e.g. OpenShift "ci/prow/*")
// report here rather than as CheckRuns. Unlike CheckRun there is no separate
// status/conclusion or completion timestamp: State is a single enum
// (EXPECTED, PENDING, SUCCESS, FAILURE, ERROR).
type StatusContext struct {
	Name  string
	State string
}

// RateLimit contains GitHub API rate limit info.
type RateLimit struct {
	Remaining int
	Limit     int
}

// ParsePRResourceID parses a resource ID like "owner/repo#123" into a PRRef.
func ParsePRResourceID(resourceID string) (PRRef, error) {
	re := regexp.MustCompile(`^([^/]+)/([^#]+)#(\d+)$`)
	matches := re.FindStringSubmatch(resourceID)
	if matches == nil {
		return PRRef{}, fmt.Errorf("invalid PR resource ID format: %q (expected owner/repo#number)", resourceID)
	}

	number, err := strconv.Atoi(matches[3])
	if err != nil {
		return PRRef{}, fmt.Errorf("invalid PR number in resource ID %q: %w", resourceID, err)
	}

	return PRRef{
		Owner:  matches[1],
		Repo:   matches[2],
		Number: number,
	}, nil
}

const graphqlEndpoint = "https://api.github.com/graphql"

// ghHTTP carries the context (resource tags, call stats), client, and
// endpoint for one poll's GitHub calls.
type ghHTTP struct {
	ctx      context.Context
	hc       *http.Client
	endpoint string
}

func defaultGHHTTP(endpoint string) ghHTTP {
	if endpoint == "" {
		endpoint = graphqlEndpoint
	}
	return ghHTTP{ctx: context.Background(), hc: &http.Client{}, endpoint: endpoint}
}

// prChunkSize caps how many PRs share one batched GraphQL query. GitHub
// aborts a GraphQL query at roughly ten seconds of execution; a single query
// covering every subscribed PR crossed that ceiling once the list reached the
// mid teens, returning 504 (or a truncated 200), which discarded the whole
// poll. Five keeps a chunk comfortably under a few seconds.
const prChunkSize = 5

// FetchPRs fetches PR data for multiple PRs in a single batched GraphQL query.
// Optional apiURL parameter allows overriding the GitHub API endpoint (for testing).
func FetchPRs(token string, prs []PRRef, apiURL ...string) ([]PRData, *RateLimit, error) {
	ep := ""
	if len(apiURL) > 0 {
		ep = apiURL[0]
	}
	return fetchPRs(defaultGHHTTP(ep), token, prs)
}

// fetchPRs splits the PRs into chunks of prChunkSize and runs one batched
// query per chunk, merging the results. A chunk that fails costs only its own
// PRs: the surviving chunks are returned, mirroring the partial-success
// handling inside a single batch below. Only a poll where nothing at all came
// back is reported as an error, so the poller still surfaces a real outage.
func fetchPRs(h ghHTTP, token string, prs []PRRef) ([]PRData, *RateLimit, error) {
	if len(prs) == 0 {
		return nil, nil, fmt.Errorf("no PRs to fetch")
	}

	var (
		all       []PRData
		rateLimit *RateLimit
		lastErr   error
		failed    int
		chunks    int
	)
	for start := 0; start < len(prs); start += prChunkSize {
		end := start + prChunkSize
		if end > len(prs) {
			end = len(prs)
		}
		chunks++
		data, rl, err := fetchPRChunk(h, token, prs[start:end])
		if err != nil {
			lastErr, failed = err, failed+1
			continue
		}
		all = append(all, data...)
		// The smallest remaining any chunk saw is the honest number to
		// report: every chunk spent from the same budget.
		if rl != nil && (rateLimit == nil || rl.Remaining < rateLimit.Remaining) {
			rateLimit = rl
		}
	}
	if failed == chunks {
		return nil, nil, lastErr
	}
	return all, rateLimit, nil
}

func fetchPRChunk(h ghHTTP, token string, prs []PRRef) ([]PRData, *RateLimit, error) {
	query := buildBatchedPRQuery(prs)

	reqBody := map[string]interface{}{
		"query": query,
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(h.ctx, "POST", h.endpoint, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := h.hc.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("GitHub API returned status %d: %s", resp.StatusCode, string(body))
	}

	var result graphQLResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// GraphQL reports partial success: when one repo cannot be resolved its
	// alias comes back null while every OTHER alias still carries valid data.
	// Bailing out here discarded the whole batch, so a single bogus
	// subscription stripped enrichment from every PR the user watches. Keep
	// the errors aside, parse what did come back, and only fail if nothing
	// usable survived.
	var partialErr error
	if len(result.Errors) > 0 {
		var errMsgs []string
		for _, e := range result.Errors {
			errMsgs = append(errMsgs, e.Message)
		}
		partialErr = fmt.Errorf("GraphQL errors: %s", strings.Join(errMsgs, "; "))
	}

	prDataList, rateLimit, err := parseGraphQLResponse(result.Data, prs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse GraphQL response: %w", err)
	}

	if len(prDataList) == 0 && partialErr != nil {
		// Nothing resolved — surface the failure rather than reporting an
		// empty success, which would look like "no PRs to update".
		return nil, nil, partialErr
	}

	return prDataList, rateLimit, nil
}

// buildBatchedPRQuery constructs a GraphQL query for multiple PRs.
func buildBatchedPRQuery(prs []PRRef) string {
	var aliases []string
	for i, pr := range prs {
		alias := fmt.Sprintf(`pr%d: repository(owner: "%s", name: "%s") {
      pullRequest(number: %d) {
        number
        state
        title
        createdAt
        updatedAt
        lastEditedAt
        reviewDecision
        mergeable
        headRefName
        baseRefName
        headRepository { name owner { login } }
        author {
          __typename
          login
          ... on User { databaseId }
          ... on Bot { databaseId }
        }
        mergedBy {
          __typename
          login
          ... on User { databaseId }
          ... on Bot { databaseId }
        }
        reviews(last: 20) {
          nodes {
            author {
              __typename
              login
              ... on User { databaseId }
              ... on Bot { databaseId }
            }
            state
            submittedAt
            body
          }
        }
        comments(last: 20) {
          nodes {
            author {
              __typename
              login
              ... on User { databaseId }
              ... on Bot { databaseId }
            }
            createdAt
            body
          }
        }
        reviewRequests(first: 50) {
          nodes {
            requestedReviewer {
              ... on User { databaseId }
            }
          }
        }
        reviewThreads(last: 20) {
          nodes {
            comments(last: 20) {
              nodes {
                fullDatabaseId
                author {
                  __typename
                  login
                  ... on User { databaseId }
                  ... on Bot { databaseId }
                }
                createdAt
                path
                body
              }
            }
          }
        }
        commits(last: 10) {
          totalCount
          nodes {
            commit {
              oid
              committedDate
              messageHeadline
              author {
                user {
                  login
                  databaseId
                }
              }
            }
          }
        }
        headChecks: commits(last: 1) {
          nodes {
            commit {
              oid
              statusCheckRollup {
                contexts(first: 100) {
                  totalCount
                  pageInfo {
                    hasNextPage
                    endCursor
                  }
                  nodes {
                    __typename
                    ... on CheckRun {
                      name
                      status
                      conclusion
                      completedAt
                    }
                    ... on StatusContext {
                      context
                      state
                      targetUrl
                    }
                  }
                }
              }
            }
          }
        }
      }
    }`, i, pr.Owner, pr.Repo, pr.Number)
		aliases = append(aliases, alias)
	}

	return fmt.Sprintf(`query {
    %s
    rateLimit {
      remaining
      limit
    }
  }`, strings.Join(aliases, "\n    "))
}

// graphQLResponse represents the top-level GraphQL response.
type graphQLResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphQLError  `json:"errors,omitempty"`
}

type graphQLError struct {
	Message string `json:"message"`
}

type graphQLData struct {
	RateLimit rateLimitData `json:"rateLimit"`
}

type rateLimitData struct {
	Remaining int `json:"remaining"`
	Limit     int `json:"limit"`
}

// parseGraphQLResponse parses the GraphQL response into PRData structs.
func parseGraphQLResponse(data json.RawMessage, prs []PRRef) ([]PRData, *RateLimit, error) {
	var rawData map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawData); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal raw data: %w", err)
	}

	// Parse rate limit
	var rateLimitData rateLimitData
	if rlRaw, ok := rawData["rateLimit"]; ok {
		if err := json.Unmarshal(rlRaw, &rateLimitData); err != nil {
			return nil, nil, fmt.Errorf("failed to unmarshal rate limit: %w", err)
		}
	}

	rateLimit := &RateLimit{
		Remaining: rateLimitData.Remaining,
		Limit:     rateLimitData.Limit,
	}

	// Parse PRs
	var result []PRData
	for i, pr := range prs {
		alias := fmt.Sprintf("pr%d", i)
		prRaw, ok := rawData[alias]
		if !ok {
			// This alias failed (unresolvable repo, permissions, deleted PR).
			// Skip just this PR: the rest of the batch is still good.
			continue
		}

		var repoData struct {
			PullRequest *prNode `json:"pullRequest"`
		}
		if err := json.Unmarshal(prRaw, &repoData); err != nil {
			// A null alias unmarshals fine; a malformed one is this PR's
			// problem alone, so skip it rather than failing every sibling.
			continue
		}

		if repoData.PullRequest == nil {
			// The repo resolved to null (this is what an unresolvable repo
			// looks like in the data alongside a GraphQL error). Skip this
			// PR only — its siblings in the batch are unaffected.
			continue
		}

		prData := parsePRNode(repoData.PullRequest, pr.Owner, pr.Repo)
		result = append(result, prData)
	}

	return result, rateLimit, nil
}

// prNode represents a PR node in the GraphQL response.
type prNode struct {
	Number         int        `json:"number"`
	State          string     `json:"state"`
	Title          string     `json:"title"`
	Author         authorNode `json:"author"`
	CreatedAt      string     `json:"createdAt"`
	UpdatedAt      string     `json:"updatedAt"`
	LastEditedAt   *string    `json:"lastEditedAt"`
	ReviewDecision *string    `json:"reviewDecision"`
	Mergeable      string     `json:"mergeable"`
	HeadRefName    string     `json:"headRefName"`
	BaseRefName    string     `json:"baseRefName"`
	HeadRepository *struct {
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"headRepository"`
	Reviews       reviewsConnection       `json:"reviews"`
	Comments      commentsConnection      `json:"comments"`
	ReviewThreads reviewThreadsConnection `json:"reviewThreads"`
	Commits       commitsConnection       `json:"commits"`
	// HeadChecks carries the head commit's check rollup alone. The rollup
	// is the expensive half of the query and only the head commit's is ever
	// read, so it is no longer asked for on every commit in Commits.
	HeadChecks     commitsConnection `json:"headChecks"`
	MergedBy       *authorNode       `json:"mergedBy"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer struct {
				DatabaseID int64 `json:"databaseId"`
			} `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
}

type reviewsConnection struct {
	Nodes []reviewNode `json:"nodes"`
}

type reviewNode struct {
	Author      authorNode `json:"author"`
	State       string     `json:"state"`
	SubmittedAt string     `json:"submittedAt"`
	Body        string     `json:"body"`
}

type commentsConnection struct {
	Nodes []commentNode `json:"nodes"`
}

type commentNode struct {
	Author    authorNode `json:"author"`
	CreatedAt string     `json:"createdAt"`
	Body      string     `json:"body"`
}

type reviewThreadsConnection struct {
	Nodes []reviewThreadNode `json:"nodes"`
}

type reviewThreadNode struct {
	Comments reviewCommentsConnection `json:"comments"`
}

type reviewCommentsConnection struct {
	Nodes []reviewCommentNode `json:"nodes"`
}

// fullDatabaseID decodes GitHub's BigInt fullDatabaseId, which is sent as a
// JSON string (the 32-bit databaseId overflows on modern comment ids). A null,
// missing or unparseable value decodes to 0, meaning unknown.
type fullDatabaseID int64

func (f *fullDatabaseID) UnmarshalJSON(b []byte) error {
	*f = 0
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		*f = fullDatabaseID(n)
	}
	return nil
}

type reviewCommentNode struct {
	DatabaseID fullDatabaseID `json:"fullDatabaseId"`
	Author     authorNode     `json:"author"`
	CreatedAt  string         `json:"createdAt"`
	Path       string         `json:"path"`
	Body       string         `json:"body"`
}

type commitsConnection struct {
	TotalCount int          `json:"totalCount"`
	Nodes      []commitNode `json:"nodes"`
}

type commitNode struct {
	Commit struct {
		OID             string `json:"oid"`
		CommittedDate   string `json:"committedDate"`
		MessageHeadline string `json:"messageHeadline"`
		Author          struct {
			User *struct {
				Login      string `json:"login"`
				DatabaseID *int64 `json:"databaseId"`
			} `json:"user"`
		} `json:"author"`
		StatusCheckRollup *statusCheckRollup `json:"statusCheckRollup"`
	} `json:"commit"`
}

type statusCheckRollup struct {
	Contexts statusCheckContexts `json:"contexts"`
}

type statusCheckContexts struct {
	TotalCount int `json:"totalCount"`
	PageInfo   struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []statusCheckContext `json:"nodes"`
}

type statusCheckContext struct {
	TypeName    string  `json:"__typename"`
	Name        string  `json:"name"`
	Status      *string `json:"status"`
	Conclusion  *string `json:"conclusion"`
	CompletedAt *string `json:"completedAt"`
	// StatusContext-only fields. StatusContext uses "context" for its name and
	// "state" for its single status enum, distinct from CheckRun's
	// name/status/conclusion. A CheckRun node simply leaves these empty.
	Context   string  `json:"context"`
	StateEnum string  `json:"state"`
	TargetURL *string `json:"targetUrl"`
}

type authorNode struct {
	Typename   string `json:"__typename"`
	Login      string `json:"login"`
	DatabaseID *int64 `json:"databaseId"` // absent for actors that aren't a User or Bot
}

// id is the actor's stable numeric ID as a decimal string, or "" when
// GitHub didn't supply one (e.g. a Mannequin or a deleted account).
func (a authorNode) id() string {
	if a.DatabaseID == nil {
		return ""
	}
	return strconv.FormatInt(*a.DatabaseID, 10)
}

// parsePRNode converts a prNode into a PRData struct.
func parsePRNode(node *prNode, owner, repo string) PRData {
	data := PRData{
		Number:     node.Number,
		Owner:      owner,
		Repo:       repo,
		State:      node.State,
		Title:      node.Title,
		Author:     node.Author.Login,
		AuthorType: authorType(node.Author.Typename),
		AuthorID:   node.Author.id(),
		CreatedAt:  node.CreatedAt,
		UpdatedAt:  node.UpdatedAt,
	}

	data.Mergeable = node.Mergeable
	data.HeadRefName = node.HeadRefName
	data.BaseRefName = node.BaseRefName
	if node.HeadRepository != nil {
		data.HeadRepoOwner = node.HeadRepository.Owner.Login
		data.HeadRepoName = node.HeadRepository.Name
	}

	if node.LastEditedAt != nil {
		data.LastEditedAt = *node.LastEditedAt
	}

	if node.ReviewDecision != nil {
		data.ReviewDecision = *node.ReviewDecision
	}

	if node.MergedBy != nil {
		data.MergedBy = node.MergedBy.Login
		data.MergedByType = authorType(node.MergedBy.Typename)
		data.MergedByID = node.MergedBy.id()
	}

	for _, rr := range node.ReviewRequests.Nodes {
		if id := rr.RequestedReviewer.DatabaseID; id != 0 {
			data.RequestedReviewerIDs = append(data.RequestedReviewerIDs, strconv.FormatInt(id, 10))
		}
	}

	// Parse reviews
	for _, r := range node.Reviews.Nodes {
		data.Reviews = append(data.Reviews, Review{
			Author:      r.Author.Login,
			AuthorType:  authorType(r.Author.Typename),
			AuthorID:    r.Author.id(),
			State:       r.State,
			SubmittedAt: r.SubmittedAt,
			Body:        r.Body,
		})
	}

	// Parse comments
	for _, c := range node.Comments.Nodes {
		data.Comments = append(data.Comments, Comment{
			Author:     c.Author.Login,
			AuthorType: authorType(c.Author.Typename),
			AuthorID:   c.Author.id(),
			CreatedAt:  c.CreatedAt,
			Body:       c.Body,
		})
	}

	// Parse review comments (inline comments from review threads)
	for _, thread := range node.ReviewThreads.Nodes {
		for _, rc := range thread.Comments.Nodes {
			data.ReviewComments = append(data.ReviewComments, ReviewComment{
				DatabaseID: int64(rc.DatabaseID),
				Author:     rc.Author.Login,
				AuthorType: authorType(rc.Author.Typename),
				AuthorID:   rc.Author.id(),
				CreatedAt:  rc.CreatedAt,
				Path:       rc.Path,
				Body:       rc.Body,
			})
		}
	}

	// Parse commits (nodes are in chronological order; last element is most recent)
	data.Commits.TotalCount = node.Commits.TotalCount
	for _, cn := range node.Commits.Nodes {
		data.Commits.Recent = append(data.Commits.Recent, CommitEntry{
			SHA:             cn.Commit.OID,
			Date:            cn.Commit.CommittedDate,
			MessageHeadline: cn.Commit.MessageHeadline,
			AuthorLogin:     commitAuthorLogin(cn),
			AuthorID:        commitAuthorID(cn),
		})
	}
	if len(node.Commits.Nodes) > 0 {
		latest := node.Commits.Nodes[len(node.Commits.Nodes)-1]
		data.Commits.LatestSHA = latest.Commit.OID
		data.Commits.LatestDate = latest.Commit.CommittedDate
	}

	// Parse check runs from statusCheckRollup (includes workflow_run-triggered checks)
	if len(node.HeadChecks.Nodes) > 0 {
		latestNode := node.HeadChecks.Nodes[len(node.HeadChecks.Nodes)-1]
		if latestNode.Commit.StatusCheckRollup != nil {
			rollup := latestNode.Commit.StatusCheckRollup.Contexts
			data.CheckRunsTotalCount = rollup.TotalCount
			data.CheckRunsHasMore = rollup.PageInfo.HasNextPage
			data.CheckRunsEndCursor = rollup.PageInfo.EndCursor
			data.CheckRuns, data.StatusContexts = appendRollupNodes(data.CheckRuns, data.StatusContexts, rollup.Nodes)
		}
	}

	return data
}

// appendRollupNodes classifies statusCheckRollup context nodes by __typename,
// appending CheckRun nodes to runs and StatusContext nodes to contexts, and
// returns the extended slices. Unknown node types are dropped. Shared by the
// initial parse and the pagination path so both surface StatusContexts (e.g.
// gated workflows) instead of silently dropping them.
func appendRollupNodes(runs []CheckRun, contexts []StatusContext, nodes []statusCheckContext) ([]CheckRun, []StatusContext) {
	for _, ctx := range nodes {
		switch ctx.TypeName {
		case "CheckRun":
			status := ""
			if ctx.Status != nil {
				status = *ctx.Status
			}
			conclusion := ""
			if ctx.Conclusion != nil {
				conclusion = *ctx.Conclusion
			}
			completedAt := ""
			if ctx.CompletedAt != nil {
				completedAt = *ctx.CompletedAt
			}
			runs = append(runs, CheckRun{
				Name:        ctx.Name,
				Status:      status,
				Conclusion:  conclusion,
				CompletedAt: completedAt,
			})
		case "StatusContext":
			contexts = append(contexts, StatusContext{
				Name:  ctx.Context,
				State: ctx.StateEnum,
			})
		}
	}
	return runs, contexts
}

// FetchRemainingCheckContexts paginates through remaining statusCheckRollup
// contexts. Called when the initial query returned hasNextPage=true. Max 10
// pages as a safety limit. Returns both CheckRuns and StatusContexts, since a
// single contexts connection interleaves both node kinds and StatusContexts can
// land beyond the first page.
func FetchRemainingCheckContexts(token, owner, repo string, prNumber int, cursor string) ([]CheckRun, []StatusContext, error) {
	return fetchRemainingCheckContexts(defaultGHHTTP(""), token, owner, repo, prNumber, cursor)
}

func fetchRemainingCheckContexts(h ghHTTP, token, owner, repo string, prNumber int, cursor string) ([]CheckRun, []StatusContext, error) {
	var allRuns []CheckRun
	var allContexts []StatusContext
	currentCursor := cursor

	for page := 0; page < 10; page++ {
		query := fmt.Sprintf(`{"query":"{repository(owner:\"%s\",name:\"%s\"){pullRequest(number:%d){commits(last:1){nodes{commit{statusCheckRollup{contexts(first:100,after:\"%s\"){pageInfo{hasNextPage endCursor}nodes{__typename ... on CheckRun{name status conclusion completedAt} ... on StatusContext{context state targetUrl}}}}}}}}}}"}`,
			owner, repo, prNumber, currentCursor)

		req, err := http.NewRequestWithContext(h.ctx, "POST", h.endpoint, bytes.NewReader([]byte(query)))
		if err != nil {
			return allRuns, allContexts, fmt.Errorf("failed to create request for page %d: %w", page+1, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")

		resp, err := h.hc.Do(req)
		if err != nil {
			return allRuns, allContexts, fmt.Errorf("failed to fetch check contexts page %d: %w", page+1, err)
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return allRuns, allContexts, fmt.Errorf("failed to read response for page %d: %w", page+1, err)
		}

		var result struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						Commits struct {
							Nodes []struct {
								Commit struct {
									StatusCheckRollup *statusCheckRollup `json:"statusCheckRollup"`
								} `json:"commit"`
							} `json:"nodes"`
						} `json:"commits"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return allRuns, allContexts, fmt.Errorf("failed to parse check contexts page %d: %w", page+1, err)
		}

		commits := result.Data.Repository.PullRequest.Commits.Nodes
		if len(commits) == 0 || commits[0].Commit.StatusCheckRollup == nil {
			break
		}

		rollup := commits[0].Commit.StatusCheckRollup.Contexts
		allRuns, allContexts = appendRollupNodes(allRuns, allContexts, rollup.Nodes)

		if !rollup.PageInfo.HasNextPage {
			break
		}
		currentCursor = rollup.PageInfo.EndCursor
	}

	return allRuns, allContexts, nil
}

// DescriptionEdit is one version of a PR's description from
// pullRequest.userContentEdits. Despite GitHub's field name ("diff"), Body is
// the complete description as of that version; nil when GitHub returns no
// text for it (the history entry was deleted). The oldest version is the
// original description, not an edit.
type DescriptionEdit struct {
	EditedAt string
	Body     *string
	Editor   authorNode // zero value when the editor's account is gone
}

const descriptionEditsQuery = `query($owner:String!,$name:String!,$number:Int!,$after:String){repository(owner:$owner,name:$name){pullRequest(number:$number){userContentEdits(first:50,after:$after){pageInfo{hasNextPage endCursor}nodes{editedAt diff editor{__typename login ... on User{databaseId} ... on Bot{databaseId}}}}}}}`

// maxDescriptionEditPages bounds one fetch (50 versions per page).
const maxDescriptionEditPages = 20

// fetchDescriptionEdits returns a PR's description versions, newest first. It
// stops after the page holding a version edited at or before stopAt (that
// version is the "before" text of the oldest newer edit), or at the last page.
func fetchDescriptionEdits(h ghHTTP, token, owner, repo string, number int, stopAt string) ([]DescriptionEdit, error) {
	var edits []DescriptionEdit
	var after *string
	for page := 1; page <= maxDescriptionEditPages; page++ {
		reqBody, err := json.Marshal(map[string]interface{}{
			"query": descriptionEditsQuery,
			"variables": map[string]interface{}{
				"owner": owner, "name": repo, "number": number, "after": after,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to marshal description edits query: %w", err)
		}
		req, err := http.NewRequestWithContext(h.ctx, "POST", h.endpoint, bytes.NewReader(reqBody))
		if err != nil {
			return nil, fmt.Errorf("failed to create request for description edits page %d: %w", page, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")

		resp, err := h.hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch description edits page %d: %w", page, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read description edits page %d: %w", page, err)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GitHub API returned status %d for description edits: %s", resp.StatusCode, string(body))
		}

		var result struct {
			Data struct {
				Repository *struct {
					PullRequest *struct {
						UserContentEdits struct {
							PageInfo struct {
								HasNextPage bool   `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
							Nodes []struct {
								EditedAt string      `json:"editedAt"`
								Diff     *string     `json:"diff"`
								Editor   *authorNode `json:"editor"`
							} `json:"nodes"`
						} `json:"userContentEdits"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
			Errors []graphQLError `json:"errors"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("failed to parse description edits page %d: %w", page, err)
		}
		if len(result.Errors) > 0 {
			return nil, fmt.Errorf("GraphQL error fetching description edits: %s", result.Errors[0].Message)
		}
		if result.Data.Repository == nil || result.Data.Repository.PullRequest == nil {
			return nil, fmt.Errorf("description edits: pull request %s/%s#%d not found", owner, repo, number)
		}

		conn := result.Data.Repository.PullRequest.UserContentEdits
		reached := false
		for _, n := range conn.Nodes {
			e := DescriptionEdit{EditedAt: n.EditedAt, Body: n.Diff}
			if n.Editor != nil {
				e.Editor = *n.Editor
			}
			edits = append(edits, e)
			if n.EditedAt <= stopAt {
				reached = true
			}
		}
		if reached || !conn.PageInfo.HasNextPage {
			break
		}
		cursor := conn.PageInfo.EndCursor
		after = &cursor
	}
	return edits, nil
}

// authorType converts GitHub's __typename into "user" or "bot".
func authorType(typename string) string {
	if typename == "Bot" {
		return "bot"
	}
	return "user"
}

// commitAuthorLogin and commitAuthorID read a commit's linked GitHub user,
// returning "" when the commit isn't linked to an account.
func commitAuthorLogin(cn commitNode) string {
	if cn.Commit.Author.User == nil {
		return ""
	}
	return cn.Commit.Author.User.Login
}

func commitAuthorID(cn commitNode) string {
	if u := cn.Commit.Author.User; u != nil && u.DatabaseID != nil {
		return strconv.FormatInt(*u.DatabaseID, 10)
	}
	return ""
}

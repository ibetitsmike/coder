package gitprovider

// This file is fork code: it reads a GitHub pull request's reviews,
// comments, state and CI since a time, for the wait_for_events tool of
// ibetitsmike/coder.

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/promoauth"
)

// PullRequestActivity is what happened on a pull request since a time,
// leaving out what the token's own user did.
type PullRequestActivity struct {
	// State is open, closed or merged. A merged pull request is merged
	// even though GitHub reports it as closed.
	State PRState
	// ClosedAt is when the pull request was closed or merged, and zero
	// while it is open.
	ClosedAt time.Time
	HeadSHA  string
	// Reviews are the reviews submitted at or after the time, oldest
	// first.
	Reviews []PullRequestEvent
	// Comments are the issue comments and review comments created at or
	// after the time, oldest first.
	Comments []PullRequestEvent
	// Checks summarizes the CI of HeadSHA. It is CheckStateNone when the
	// checks were not read.
	Checks CheckSummary
	// ViewerLogin is the login of the token's own user.
	ViewerLogin string
}

// PullRequestEvent is one review or comment on a pull request.
type PullRequestEvent struct {
	ID     int64
	Author string
	// State is the lower-case GitHub review state (approved,
	// changes_requested, commented, dismissed) for reviews and empty for
	// comments.
	State string
	// URL is the event's html_url.
	URL string
	// CreatedAt is submitted_at for reviews and created_at for comments.
	CreatedAt time.Time
}

// CheckState is the summarized CI state of a commit.
type CheckState string

const (
	// CheckStateNone means the commit has no check runs and no commit
	// statuses.
	CheckStateNone CheckState = "none"
	// CheckStatePending means a check run has not completed, or a commit
	// status is pending.
	CheckStatePending CheckState = "pending"
	// CheckStateSuccess means every check run and commit status passed.
	CheckStateSuccess CheckState = "success"
	// CheckStateFailure means a check run or commit status failed.
	CheckStateFailure CheckState = "failure"
)

// CheckSummary is the CI state of a commit over its check runs and commit
// statuses.
type CheckSummary struct {
	State CheckState
	// Total counts check runs and commit statuses.
	Total int
	// Failed counts failed check runs and failed commit statuses.
	Failed int
	// UpdatedAt is the newest completion of a check run or update of a
	// commit status, so a rerun that ends in the same state still moves it.
	UpdatedAt time.Time
}

// ErrPullRequestActivityUnsupported is returned by FetchPullRequestActivity
// for providers other than GitHub.
var ErrPullRequestActivityUnsupported = xerrors.New("pull request activity is only available for GitHub")

// ErrGitHubAuthInvalid is returned when GitHub rejects the token with 401,
// such as a token that GitHub revoked or that was deleted with its account.
// Its text carries no GitHub response body.
var ErrGitHubAuthInvalid = xerrors.New("the GitHub token is invalid or was revoked (401)")

// forkGitHubStatusError maps a GitHub status that fork code handles to its
// error before the generic one builds a message with the GitHub body. It
// returns nil for every other status.
func forkGitHubStatusError(resp *http.Response) error {
	if resp.StatusCode == http.StatusUnauthorized {
		// The GitHub body is suppressed, but it is still drained, so the
		// transport can reuse the connection: a revoked token shared by
		// concurrent rows would otherwise force one connection per failed
		// request.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
		return xerrors.Errorf("github request failed with status 401: %w", ErrGitHubAuthInvalid)
	}
	return nil
}

// FetchPullRequestActivity reads the activity of the pull request ref since
// since. Reviews and comments by the token's own user are left out, so an
// agent that acts with the user's token does not see its own activity. CI is
// only read when includeChecks is true, because reading it needs the Checks
// permission. A viewerLogin from an earlier read skips the read of the
// token's user. Only GitHub is supported. Rate limit errors are
// *RateLimitError.
func FetchPullRequestActivity(
	ctx context.Context,
	p Provider,
	token string,
	ref PRRef,
	since time.Time,
	includeChecks bool,
	viewerLogin string,
) (*PullRequestActivity, error) {
	g, ok := p.(*githubProvider)
	if !ok {
		return nil, ErrPullRequestActivityUnsupported
	}
	// GitHub timestamps have whole seconds, so an event in the same second
	// as since counts as at or after it.
	since = since.UTC().Truncate(time.Second)

	viewer := struct {
		Login string `json:"login"`
	}{Login: viewerLogin}
	if viewer.Login == "" {
		if err := g.decodeJSON(ctx, g.apiBaseURL+"/user", token, &viewer, promoauth.SourceGitAPIAuthUser); err != nil {
			return nil, xerrors.Errorf("fetch github viewer: %w", err)
		}
	}

	repoEndpoint := fmt.Sprintf(
		"%s/repos/%s/%s",
		g.apiBaseURL,
		url.PathEscape(ref.Owner),
		url.PathEscape(ref.Repo),
	)
	pullEndpoint := fmt.Sprintf("%s/pulls/%d", repoEndpoint, ref.Number)

	var pull struct {
		State    string     `json:"state"`
		Merged   bool       `json:"merged"`
		ClosedAt *time.Time `json:"closed_at"`
		Head     struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := g.decodeJSON(ctx, pullEndpoint, token, &pull, promoauth.SourceGitProviderPullRequest); err != nil {
		return nil, xerrors.Errorf("fetch pull request: %w", err)
	}
	state := PRState(strings.ToLower(strings.TrimSpace(pull.State)))
	if pull.Merged {
		state = PRStateMerged
	}

	isOwn := func(login string) bool {
		return viewer.Login != "" && strings.EqualFold(login, viewer.Login)
	}

	reviews, err := fetchAllPages(ctx, g, pullEndpoint+"/reviews?", token, promoauth.SourceGitProviderReviews, listItems[githubActivityReview])
	if err != nil {
		return nil, xerrors.Errorf("fetch pull request reviews: %w", err)
	}
	activity := &PullRequestActivity{
		State:       state,
		HeadSHA:     pull.Head.SHA,
		Checks:      CheckSummary{State: CheckStateNone},
		ViewerLogin: viewer.Login,
	}
	if pull.ClosedAt != nil && state != PRStateOpen {
		activity.ClosedAt = *pull.ClosedAt
	}
	for _, r := range reviews {
		reviewState := strings.ToLower(strings.TrimSpace(r.State))
		// Pending reviews are drafts that are not submitted yet.
		if reviewState == "" || reviewState == "pending" ||
			r.SubmittedAt.Before(since) || isOwn(r.User.Login) {
			continue
		}
		activity.Reviews = append(activity.Reviews, PullRequestEvent{
			ID:        r.ID,
			Author:    r.User.Login,
			State:     reviewState,
			URL:       r.HTMLURL,
			CreatedAt: r.SubmittedAt,
		})
	}
	sortPullRequestEvents(activity.Reviews)

	// GitHub's since is exclusive, so ask for one second earlier.
	commentsQuery := "?since=" + url.QueryEscape(since.Add(-time.Second).Format(time.RFC3339)) + "&"
	for _, endpoint := range []struct {
		name string
		url  string
	}{
		{name: "issue comments", url: fmt.Sprintf("%s/issues/%d/comments", repoEndpoint, ref.Number)},
		{name: "review comments", url: pullEndpoint + "/comments"},
	} {
		comments, err := fetchAllPages(ctx, g, endpoint.url+commentsQuery, token, promoauth.SourceGitProviderPullRequest, listItems[githubActivityComment])
		if err != nil {
			return nil, xerrors.Errorf("fetch pull request %s: %w", endpoint.name, err)
		}
		for _, c := range comments {
			// GitHub's since filters on updated_at, so an old comment
			// that was edited is listed too.
			if c.CreatedAt.Before(since) || isOwn(c.User.Login) {
				continue
			}
			activity.Comments = append(activity.Comments, PullRequestEvent{
				ID:        c.ID,
				Author:    c.User.Login,
				URL:       c.HTMLURL,
				CreatedAt: c.CreatedAt,
			})
		}
	}
	sortPullRequestEvents(activity.Comments)

	if !includeChecks || pull.Head.SHA == "" {
		return activity, nil
	}
	commitEndpoint := repoEndpoint + "/commits/" + url.PathEscape(pull.Head.SHA)

	// GitHub keeps every run of a commit, so a check that was canceled and
	// then run again appears twice. Only the newest run of each check name
	// in each check suite counts, which matches GitHub's status rollup. A
	// suite belongs to one app, and two workflows are two suites.
	totalRuns := 0
	checkRuns, err := fetchAllPages(ctx, g, commitEndpoint+"/check-runs?", token, promoauth.SourceGitProviderPullRequest, func(page githubCheckRunsPage) []githubCheckRun {
		totalRuns = page.TotalCount
		return page.CheckRuns
	})
	if err != nil {
		return nil, xerrors.Errorf("fetch commit check runs: %w", err)
	}
	type checkKey struct {
		appID   int64
		suiteID int64
		name    string
	}
	latest := make(map[checkKey]int, len(checkRuns))
	for i, run := range checkRuns {
		key := checkKey{appID: run.App.ID, suiteID: run.CheckSuite.ID, name: run.Name}
		if j, ok := latest[key]; !ok || run.ID > checkRuns[j].ID {
			latest[key] = i
		}
	}
	var combined struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
		Statuses   []struct {
			State     string    `json:"state"`
			UpdatedAt time.Time `json:"updated_at"`
		} `json:"statuses"`
	}
	if err := g.decodeJSON(ctx, commitEndpoint+"/status?per_page=100", token, &combined, promoauth.SourceGitProviderPullRequest); err != nil {
		return nil, xerrors.Errorf("fetch commit status: %w", err)
	}

	checks := CheckSummary{Total: len(latest) + combined.TotalCount}
	// Runs past the page cap may still be running or have failed, so CI
	// does not count as settled.
	pending := totalRuns > len(checkRuns)
	for _, i := range latest {
		run := checkRuns[i]
		if run.CompletedAt.After(checks.UpdatedAt) {
			checks.UpdatedAt = run.CompletedAt
		}
		if !strings.EqualFold(run.Status, "completed") {
			pending = true
			continue
		}
		switch strings.ToLower(run.Conclusion) {
		// GitHub spells the cancelled conclusion with two l in its API.
		//nolint:misspell // GitHub's check run conclusion is spelled cancelled.
		case "failure", "timed_out", "cancelled", "action_required", "startup_failure", "stale":
			checks.Failed++
		}
	}
	for _, status := range combined.Statuses {
		if status.UpdatedAt.After(checks.UpdatedAt) {
			checks.UpdatedAt = status.UpdatedAt
		}
	}
	// The combined status is pending when the commit has no statuses at
	// all, so it only counts when there are statuses.
	if combined.TotalCount > 0 {
		switch strings.ToLower(combined.State) {
		case "failure", "error":
			failed := 0
			for _, status := range combined.Statuses {
				switch strings.ToLower(status.State) {
				case "failure", "error":
					failed++
				}
			}
			// The failed statuses may be past the first page.
			checks.Failed += max(failed, 1)
		case "pending":
			pending = true
		}
	}
	switch {
	case checks.Failed > 0:
		checks.State = CheckStateFailure
	case pending:
		checks.State = CheckStatePending
	case checks.Total > 0:
		checks.State = CheckStateSuccess
	default:
		checks.State = CheckStateNone
	}
	activity.Checks = checks
	return activity, nil
}

type githubActivityReview struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	SubmittedAt time.Time `json:"submitted_at"`
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
}

type githubActivityComment struct {
	ID        int64     `json:"id"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

type githubCheckRun struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	CompletedAt time.Time `json:"completed_at"`
	App         struct {
		ID int64 `json:"id"`
	} `json:"app"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

type githubCheckRunsPage struct {
	TotalCount int              `json:"total_count"`
	CheckRuns  []githubCheckRun `json:"check_runs"`
}

// maxActivityPages bounds how many pages of 100 one list reads, so a pull
// request with a huge history cannot use up the rate limit.
const maxActivityPages = 10

// fetchAllPages reads up to maxActivityPages pages of a GitHub list, taking
// the entries of each decoded page P with items. endpoint must end in "?" or
// "&".
func fetchAllPages[P, T any](ctx context.Context, g *githubProvider, endpoint, token string, source promoauth.Oauth2Source, items func(P) []T) ([]T, error) {
	var all []T
	for page := 1; page <= maxActivityPages; page++ {
		var decoded P
		if err := g.decodeJSON(ctx, fmt.Sprintf("%sper_page=100&page=%d", endpoint, page), token, &decoded, source); err != nil {
			return nil, err
		}
		entries := items(decoded)
		all = append(all, entries...)
		if len(entries) < 100 {
			break
		}
	}
	return all, nil
}

// listItems is the items function of fetchAllPages for a list that is a
// JSON array.
func listItems[T any](page []T) []T {
	return page
}

func sortPullRequestEvents(events []PullRequestEvent) {
	slices.SortFunc(events, func(a, b PullRequestEvent) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

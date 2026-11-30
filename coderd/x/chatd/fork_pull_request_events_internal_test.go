package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/externalauth/gitprovider"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const (
	testPullRequestURL = "https://github.com/org/repo/pull/7"
	testHeadSHA        = "0123456789abcdef0123456789abcdef01234567"
	testNewHeadSHA     = "fedcba9876543210fedcba9876543210fedcba98"
)

// fakePullRequestActivity stands in for Server.forkPullRequestActivity: it
// returns a scripted activity or error and records its arguments.
type fakePullRequestActivity struct {
	mu       sync.Mutex
	activity gitprovider.PullRequestActivity
	err      error
	calls    []fakePullRequestCall
}

type fakePullRequestCall struct {
	ownerID       uuid.UUID
	url           string
	since         time.Time
	includeChecks bool
	viewerLogin   string
	// boundedRead is whether the read's deadline is at most
	// pullRequestReadTimeout away.
	boundedRead bool
}

func (f *fakePullRequestActivity) fetch(ctx context.Context, ownerID uuid.UUID, pullRequestURL string, since time.Time, includeChecks bool, viewerLogin string) (*gitprovider.PullRequestActivity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	deadline, ok := ctx.Deadline()
	boundedRead := ok && time.Until(deadline) <= pullRequestReadTimeout
	f.calls = append(f.calls, fakePullRequestCall{ownerID: ownerID, url: pullRequestURL, since: since, includeChecks: includeChecks, viewerLogin: viewerLogin, boundedRead: boundedRead})
	if f.err != nil {
		return nil, f.err
	}
	activity := f.activity
	return &activity, nil
}

func (f *fakePullRequestActivity) set(activity gitprovider.PullRequestActivity, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activity, f.err = activity, err
}

func (f *fakePullRequestActivity) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func openPullRequest(checks gitprovider.CheckState) gitprovider.PullRequestActivity {
	return gitprovider.PullRequestActivity{
		State:       gitprovider.PRStateOpen,
		HeadSHA:     testHeadSHA,
		Checks:      gitprovider.CheckSummary{State: checks, Total: 3},
		ViewerLogin: "owner",
	}
}

// pollOnce runs one pass of the pull request poller of the worker at now.
func (w *chatWorker) pollOnce(ctx context.Context, now time.Time) {
	fdb, err := forkdb.From(w.opts.Store)
	if err != nil {
		panic(err)
	}
	//nolint:gocritic // The poller reads the pull requests of every chat.
	w.server.pollPullRequests(dbauthz.AsChatd(ctx), fdb, now)
}

// pollAndWake runs one pass of the pull request poller and then one of the
// waker at now.
func (w *chatWorker) pollAndWake(ctx context.Context, now time.Time) {
	w.pollOnce(ctx, now)
	w.wakeupOnce(ctx, now)
}

// pullRequestWatch returns the event of the pull_request watch of the
// wake-up, with the spec the poller wrote.
func (f *workerTestFixture) pullRequestWatch(t *testing.T, wakeupID uuid.UUID) wakeupEvent {
	t.Helper()
	var events []wakeupEvent
	require.NoError(t, json.Unmarshal(f.wakeupEvents(t, wakeupID), &events))
	for _, event := range events {
		if event.Type == wakeupEventPullRequest {
			return event
		}
	}
	t.Fatal("the wake-up has no pull_request watch")
	return wakeupEvent{}
}

// pullRequestWatchOfWakeup returns the pull_request watch event of the
// named wake-up, distinct from pullRequestWatch only in name at call sites
// that hold two wake-ups.
func (f *workerTestFixture) pullRequestWatchOfWakeup(t *testing.T, wakeupID uuid.UUID) wakeupEvent {
	return f.pullRequestWatch(t, wakeupID)
}

func TestWaitForEventsPullRequestTool(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	// Longer than pullRequestReadTimeout, so the fake can tell that the
	// tool bounds its read.
	ctx := dbauthz.AsChatd(testutil.Context(t, testutil.WaitSuperLong))
	coordinator := f.createWakeupChat(t)
	running := f.createChildAgent(t, coordinator, "running", database.ChatStatusRunning)

	mClock := quartz.NewMock(t)
	mClock.Set(wakeupTestSlot)
	server := newUnstartedServer(t, f.pubsub, f.db, withInternalTestServerClock(mClock))
	server.experiments = codersdk.Experiments{codersdk.ExperimentForkChatWakeups}
	fake := &fakePullRequestActivity{activity: openPullRequest(gitprovider.CheckStatePending)}
	server.forkPullRequestActivity = fake.fetch
	waitCall := func(callID uuid.UUID, args waitForEventsArgs, wantError bool) (waitForEventsResult, string) {
		t.Helper()
		tools, err := server.appendForkTools(ctx, nil, coordinator, coordinator.LastModelConfigID)
		require.NoError(t, err)
		content := runChatTodoTool(workspacesdk.WithToolCallID(ctx, callID), t, tools, waitForEventsToolName, args, wantError)
		var result waitForEventsResult
		if !wantError {
			require.NoError(t, json.Unmarshal([]byte(content), &result), content)
		}
		return result, content
	}
	wantPullRequest := &waitForEventsPullRequest{
		URL:         testPullRequestURL,
		On:          []string{"review", "comment", "checks", "closed"},
		HeadSHA:     testHeadSHA,
		ChecksState: "pending",
	}

	// A pull request alone watches no children, although one is running.
	onlyID := uuid.New()
	only, _ := waitCall(onlyID, waitForEventsArgs{PullRequestURL: "  " + testPullRequestURL + " "}, false)
	require.Empty(t, only.Children)
	require.Equal(t, wantPullRequest, only.PullRequest)
	row := f.wakeup(t, onlyID)
	require.Equal(t, defaultPullRequestWaitPrompt, row.Prompt)
	require.JSONEq(t, fmt.Sprintf(`[{"type":"pull_request","url":%q,"on":["review","comment","checks","closed"],"since":%q,"head_sha":%q,"checks_state":"pending","viewer_login":"owner","next_poll_at":%q}]`,
		testPullRequestURL, wakeupTestSlot.Format(time.RFC3339), testHeadSHA, wakeupTestSlot.Add(pullRequestPollInterval).Format(time.RFC3339)), string(f.wakeupEvents(t, row.ID)))
	require.Equal(t, []fakePullRequestCall{{ownerID: coordinator.OwnerID, url: testPullRequestURL, since: wakeupTestSlot, includeChecks: true, boundedRead: true}}, fake.calls)

	// With children too, both are watched, and the events keep their order.
	both, _ := waitCall(uuid.New(), waitForEventsArgs{
		ChildChatIDs:      []string{running.ID.String()},
		PullRequestURL:    testPullRequestURL,
		PullRequestEvents: []string{"checks", "review"},
	}, false)
	require.Equal(t, []uuid.UUID{running.ID}, []uuid.UUID{both.Children[0].ChatID})
	require.Equal(t, []string{"review", "checks"}, both.PullRequest.On)
	require.JSONEq(t, fmt.Sprintf(`[{"type":"child_done","chat_id":%q},{"type":"pull_request","url":%q,"on":["review","checks"],"since":%q,"head_sha":%q,"checks_state":"pending","viewer_login":"owner","next_poll_at":%q}]`,
		running.ID, testPullRequestURL, wakeupTestSlot.Format(time.RFC3339), testHeadSHA, wakeupTestSlot.Add(pullRequestPollInterval).Format(time.RFC3339)), string(f.wakeupEvents(t, both.ID)))
	require.Equal(t, defaultPullRequestWaitPrompt, f.wakeup(t, both.ID).Prompt)

	// A watch without checks does not read CI, which needs a permission that
	// the other events do not.
	waitCall(uuid.New(), waitForEventsArgs{PullRequestURL: testPullRequestURL, PullRequestEvents: []string{"review"}}, false)
	require.False(t, fake.calls[len(fake.calls)-1].includeChecks)

	closed := openPullRequest(gitprovider.CheckStateSuccess)
	closed.State = gitprovider.PRStateClosed
	merged := closed
	merged.State = gitprovider.PRStateMerged
	for name, tc := range map[string]struct {
		activity gitprovider.PullRequestActivity
		err      error
		noFunc   bool
		args     waitForEventsArgs
		wantErr  string
		// local marks an argument error that is found before the pull
		// request read, which costs the owner's quota.
		local bool
	}{
		"Closed":              {activity: closed, args: waitForEventsArgs{PullRequestURL: testPullRequestURL}, wantErr: "pull request " + testPullRequestURL + " is already closed"},
		"Merged":              {activity: merged, args: waitForEventsArgs{PullRequestURL: testPullRequestURL}, wantErr: "is already merged"},
		"FetchError":          {err: xerrors.New("the chat owner has no linked account for github.com"), args: waitForEventsArgs{PullRequestURL: testPullRequestURL}, wantErr: "no linked account for github.com"},
		"AuthInvalid":         {err: xerrors.Errorf("the chat owner's link to the GitHub external auth provider \"github\" is invalid or was revoked: re-link it in Coder: %w", gitprovider.ErrGitHubAuthInvalid), args: waitForEventsArgs{PullRequestURL: testPullRequestURL}, wantErr: "re-link it in Coder"},
		"NotAvailable":        {noFunc: true, args: waitForEventsArgs{PullRequestURL: testPullRequestURL}, wantErr: "pull request events are not available"},
		"UnknownEvent":        {args: waitForEventsArgs{PullRequestURL: testPullRequestURL, PullRequestEvents: []string{"review", "merged"}}, wantErr: `unknown pull_request_events value "merged", valid values are review, comment, checks, closed`},
		"EventsWithoutURL":    {args: waitForEventsArgs{PullRequestEvents: []string{"review"}}, wantErr: "pull_request_events requires pull_request_url"},
		"UnknownChildWithURL": {activity: openPullRequest(gitprovider.CheckStateNone), args: waitForEventsArgs{PullRequestURL: testPullRequestURL, ChildChatIDs: []string{uuid.NewString()}}, wantErr: "is not a child of this chat", local: true},
		"BadExpiryWithURL":    {activity: openPullRequest(gitprovider.CheckStateNone), args: waitForEventsArgs{PullRequestURL: testPullRequestURL, ExpiresInSeconds: new(30)}, wantErr: "expires_in_seconds", local: true},
	} {
		t.Logf("case %s", name)
		fake.set(tc.activity, tc.err)
		server.forkPullRequestActivity = fake.fetch
		if tc.noFunc {
			server.forkPullRequestActivity = nil
		}
		calls := fake.callCount()
		_, content := waitCall(uuid.New(), tc.args, true)
		require.Contains(t, content, tc.wantErr)
		if tc.local {
			require.Equal(t, calls, fake.callCount(), "the pull request is not read")
		}
	}
	server.forkPullRequestActivity = fake.fetch

	// A pull request that closes during the baseline read is watched, so
	// the first poll reports the closure.
	closedDuringRead := closed
	closedDuringRead.ClosedAt = wakeupTestSlot.Add(time.Second)
	fake.set(closedDuringRead, nil)
	closing, _ := waitCall(uuid.New(), waitForEventsArgs{PullRequestURL: testPullRequestURL}, false)
	require.Equal(t, testPullRequestURL, closing.PullRequest.URL)

	// Reviews and comments of the second of the baseline read are stored as
	// seen. A later one was created during the read and is left to the poll.
	withReview := openPullRequest(gitprovider.CheckStatePending)
	withReview.Reviews = []gitprovider.PullRequestEvent{
		{ID: 1, Author: "alice", State: "approved", URL: testPullRequestURL + "#pullrequestreview-1", CreatedAt: wakeupTestSlot},
		{ID: 2, Author: "alice", State: "approved", URL: testPullRequestURL + "#pullrequestreview-2", CreatedAt: wakeupTestSlot.Add(time.Second)},
	}
	fake.set(withReview, nil)
	seen, _ := waitCall(uuid.New(), waitForEventsArgs{PullRequestURL: testPullRequestURL}, false)
	var seenEvents []wakeupEvent
	require.NoError(t, json.Unmarshal(f.wakeupEvents(t, seen.ID), &seenEvents))
	require.Equal(t, []string{testPullRequestURL + "#pullrequestreview-1"}, seenEvents[0].Seen)

	// CI that settled during the baseline read keeps the start of the read
	// as its baseline time, so the first poll reports it.
	settledDuringRead := openPullRequest(gitprovider.CheckStateSuccess)
	settledDuringRead.Checks.UpdatedAt = wakeupTestSlot.Add(time.Second)
	fake.set(settledDuringRead, nil)
	settled, _ := waitCall(uuid.New(), waitForEventsArgs{PullRequestURL: testPullRequestURL}, false)
	var settledEvents []wakeupEvent
	require.NoError(t, json.Unmarshal(f.wakeupEvents(t, settled.ID), &settledEvents))
	require.Equal(t, wakeupTestSlot, settledEvents[0].ChecksUpdatedAt)

	// A replay returns the stored baseline without reading the pull request.
	fake.set(merged, nil)
	calls := fake.callCount()
	replayed, _ := waitCall(onlyID, waitForEventsArgs{PullRequestURL: testPullRequestURL}, false)
	require.Equal(t, only, replayed)
	require.Equal(t, calls, fake.callCount())

	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	rows, err := fdb.ListChatWakeupsByChatID(ctx, forkdb.ListChatWakeupsByChatIDParams{ChatID: coordinator.ID})
	require.NoError(t, err)
	require.Len(t, rows, 6, "refused calls create nothing")
}

// pullRequestEvents returns the events of a wake-up that watches the test
// pull request for on since an hour before wakeupTestSlot, from a baseline of
// head and checks that already listed the events at the seen URLs.
func pullRequestEvents(on []string, head string, checks gitprovider.CheckState, seen ...string) []wakeupEvent {
	return []wakeupEvent{{
		Type:        wakeupEventPullRequest,
		URL:         testPullRequestURL,
		On:          on,
		Since:       wakeupTestSlot.Add(-time.Hour),
		HeadSHA:     head,
		ChecksState: string(checks),
		Seen:        seen,
	}}
}

func TestWakeupPullRequestEvents(t *testing.T) {
	t.Parallel()
	all := pullRequestEventKinds
	review := gitprovider.PullRequestEvent{ID: 1, Author: "alice", State: "approved", URL: testPullRequestURL + "#pullrequestreview-1", CreatedAt: wakeupTestSlot.Add(-time.Minute)}
	comment := gitprovider.PullRequestEvent{ID: 2, Author: "bob", URL: testPullRequestURL + "#issuecomment-2", CreatedAt: wakeupTestSlot.Add(-2 * time.Minute)}
	withActivity := func(activity gitprovider.PullRequestActivity, edit func(*gitprovider.PullRequestActivity)) gitprovider.PullRequestActivity {
		edit(&activity)
		return activity
	}
	manyComments := make([]gitprovider.PullRequestEvent, 0, maxPullRequestSummaryItems+2)
	for i := range maxPullRequestSummaryItems + 2 {
		manyComments = append(manyComments, gitprovider.PullRequestEvent{ID: int64(i), Author: "bob", URL: fmt.Sprintf("%s#issuecomment-%d", testPullRequestURL, i), CreatedAt: wakeupTestSlot.Add(time.Duration(i-100) * time.Second)})
	}
	header := "Pull request " + testPullRequestURL + " has new activity:"

	for _, tc := range []struct {
		name         string
		on           []string
		baselineHead string
		baseline     gitprovider.CheckState
		seen         []string
		activity     gitprovider.PullRequestActivity
		// wantLines is the summary, or nil when no message is due.
		wantLines []string
	}{
		{
			name: "NoActivity", on: all, baselineHead: testHeadSHA, baseline: gitprovider.CheckStatePending,
			activity: openPullRequest(gitprovider.CheckStatePending),
		},
		{
			name: "ReviewAndComment", on: all, baselineHead: testHeadSHA, baseline: gitprovider.CheckStatePending,
			activity: withActivity(openPullRequest(gitprovider.CheckStatePending), func(a *gitprovider.PullRequestActivity) {
				a.Reviews = []gitprovider.PullRequestEvent{review}
				a.Comments = []gitprovider.PullRequestEvent{comment}
			}),
			wantLines: []string{
				header,
				"- comment by bob (" + comment.URL + ")",
				"- review by alice: approved (" + review.URL + ")",
				"- checks: pending, 0 of 3 failed, on 0123456789ab",
			},
		},
		{
			name: "BaselineEventsIgnored", on: all, baselineHead: testHeadSHA, baseline: gitprovider.CheckStatePending,
			seen: []string{review.URL},
			activity: withActivity(openPullRequest(gitprovider.CheckStatePending), func(a *gitprovider.PullRequestActivity) {
				a.Reviews = []gitprovider.PullRequestEvent{review}
			}),
		},
		{
			name: "NewCommentAfterBaselineEvents", on: all, baselineHead: testHeadSHA, baseline: gitprovider.CheckStatePending,
			seen: []string{review.URL},
			activity: withActivity(openPullRequest(gitprovider.CheckStatePending), func(a *gitprovider.PullRequestActivity) {
				a.Reviews = []gitprovider.PullRequestEvent{review}
				a.Comments = []gitprovider.PullRequestEvent{comment}
			}),
			wantLines: []string{
				header,
				"- comment by bob (" + comment.URL + ")",
				"- checks: pending, 0 of 3 failed, on 0123456789ab",
			},
		},
		{
			name: "ChecksOnlyIgnoresComment", on: []string{"checks"}, baselineHead: testHeadSHA, baseline: gitprovider.CheckStatePending,
			activity: withActivity(openPullRequest(gitprovider.CheckStatePending), func(a *gitprovider.PullRequestActivity) {
				a.Comments = []gitprovider.PullRequestEvent{comment}
			}),
		},
		{
			name: "ChecksSettle", on: []string{"checks"}, baselineHead: testHeadSHA, baseline: gitprovider.CheckStatePending,
			activity:  openPullRequest(gitprovider.CheckStateSuccess),
			wantLines: []string{header, "- checks: success, 0 of 3 failed, on 0123456789ab"},
		},
		{
			name: "ChecksUnchanged", on: all, baselineHead: testHeadSHA, baseline: gitprovider.CheckStateSuccess,
			activity: openPullRequest(gitprovider.CheckStateSuccess),
		},
		{
			name: "ChecksRerunSameState", on: []string{"checks"}, baselineHead: testHeadSHA, baseline: gitprovider.CheckStateSuccess,
			activity: withActivity(openPullRequest(gitprovider.CheckStateSuccess), func(a *gitprovider.PullRequestActivity) {
				a.Checks.UpdatedAt = wakeupTestSlot.Add(-time.Minute)
			}),
			wantLines: []string{header, "- checks: success, 0 of 3 failed, on 0123456789ab"},
		},
		{
			name: "NewHeadPending", on: []string{"checks"}, baselineHead: testHeadSHA, baseline: gitprovider.CheckStateSuccess,
			activity: withActivity(openPullRequest(gitprovider.CheckStatePending), func(a *gitprovider.PullRequestActivity) {
				a.HeadSHA = testNewHeadSHA
			}),
		},
		{
			name: "NewHeadFailure", on: []string{"checks"}, baselineHead: testHeadSHA, baseline: gitprovider.CheckStateFailure,
			activity: withActivity(openPullRequest(gitprovider.CheckStateFailure), func(a *gitprovider.PullRequestActivity) {
				a.HeadSHA = testNewHeadSHA
				a.Checks.Failed = 1
			}),
			wantLines: []string{header, "- checks: failure, 1 of 3 failed, on fedcba987654"},
		},
		{
			name: "Merged", on: []string{"closed"}, baselineHead: testHeadSHA, baseline: gitprovider.CheckStateSuccess,
			activity: withActivity(openPullRequest(gitprovider.CheckStateSuccess), func(a *gitprovider.PullRequestActivity) {
				a.State = gitprovider.PRStateMerged
			}),
			wantLines: []string{header, "- state: merged"},
		},
		{
			name: "ManyComments", on: []string{"comment"}, baselineHead: testHeadSHA, baseline: gitprovider.CheckStateNone,
			activity: withActivity(openPullRequest(gitprovider.CheckStateNone), func(a *gitprovider.PullRequestActivity) {
				a.Comments = manyComments
			}),
			wantLines: func() []string {
				lines := []string{header}
				for _, c := range manyComments[:maxPullRequestSummaryItems] {
					lines = append(lines, "- comment by bob ("+c.URL+")")
				}
				return append(lines, "- and 2 more")
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := f.createWakeupChat(t)
			wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
				Kind: forkdb.ChatWakeupKindEvents,
			}, pullRequestEvents(tc.on, tc.baselineHead, tc.baseline, tc.seen...)...)
			worker := f.newArchiveWorker(t, nil, nil, nil)
			fake := &fakePullRequestActivity{activity: tc.activity}
			worker.server.forkPullRequestActivity = fake.fetch
			now := wakeupTestSlot.Add(time.Second)

			worker.pollAndWake(ctx, now)
			require.Equal(t, []fakePullRequestCall{{
				ownerID:       chat.OwnerID,
				url:           testPullRequestURL,
				since:         wakeupTestSlot.Add(-time.Hour),
				includeChecks: slices.Contains(tc.on, pullRequestEventChecks),
				boundedRead:   true,
			}}, fake.calls)
			got := f.wakeup(t, wakeup.ID)
			if tc.wantLines == nil {
				require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))
				require.Empty(t, f.deliveredWatches(t, wakeup.ID))
				require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
				watch := f.pullRequestWatch(t, wakeup.ID)
				// The poller adds the time its pass took to now.
				require.WithinDuration(t, now.Add(pullRequestPollInterval), watch.NextPollAt, time.Minute)
				require.WithinDuration(t, now, watch.PolledAt, time.Minute)
				require.Equal(t, "owner", watch.ViewerLogin)
				// The poll is not due yet, so the next pass reads nothing.
				worker.pollOnce(ctx, now.Add(pullRequestPollInterval-time.Second))
				require.Len(t, fake.calls, 1)
				return
			}
			require.Equal(t, []string{wakeup.Prompt + "\n\n" + strings.Join(tc.wantLines, "\n")}, f.wakeMessages(t, chat, wakeup.Prompt))
			require.Equal(t, []string{testPullRequestURL}, f.deliveredWatches(t, wakeup.ID))
			require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
			require.Equal(t, "done", got.StatusReason.String)
		})
	}
}

// A failed read never pauses or completes the wake-up: the poller reads
// again later, after the rate limit resets for a rate limit.
func TestWakeupPullRequestReadFailures(t *testing.T) {
	t.Parallel()
	now := wakeupTestSlot.Add(time.Second)
	for _, tc := range []struct {
		name      string
		err       error
		withChild bool
		wantNext  time.Time
	}{
		{name: "RateLimit", err: &gitprovider.RateLimitError{RetryAfter: now.Add(10 * time.Minute)}, wantNext: now.Add(10 * time.Minute)},
		{name: "RateLimitWithRunningChild", err: &gitprovider.RateLimitError{RetryAfter: now.Add(10 * time.Minute)}, withChild: true, wantNext: now.Add(10 * time.Minute)},
		{name: "RateLimitResetsSooner", err: &gitprovider.RateLimitError{RetryAfter: now.Add(10 * time.Second)}, wantNext: now.Add(pullRequestPollInterval)},
		{name: "AuthInvalid", err: xerrors.Errorf("read pull request: the chat owner's link to the GitHub external auth provider \"github\" is invalid or was revoked: re-link it in Coder: %w", gitprovider.ErrGitHubAuthInvalid), wantNext: now.Add(pullRequestAuthRetry)},
		{name: "OtherError", err: xerrors.New("github is down"), wantNext: now.Add(pullRequestErrorRetry)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := f.createWakeupChat(t)
			events := pullRequestEvents(pullRequestEventKinds, testHeadSHA, gitprovider.CheckStatePending)
			if tc.withChild {
				child := f.createChildAgent(t, chat, "child", database.ChatStatusRunning)
				events = append(childDoneEvents(child), events...)
			}
			wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
				Kind: forkdb.ChatWakeupKindEvents,
			}, events...)
			worker := f.newArchiveWorker(t, nil, nil, nil)
			fake := &fakePullRequestActivity{err: tc.err}
			worker.server.forkPullRequestActivity = fake.fetch

			worker.pollAndWake(ctx, now)
			require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))
			require.Empty(t, f.wakeupRunStatuses(t, wakeup.ID))
			require.Equal(t, forkdb.ChatWakeupStatusActive, f.wakeup(t, wakeup.ID).Status)
			watch := f.pullRequestWatch(t, wakeup.ID)
			// The poller adds the time its pass took to now.
			require.WithinDuration(t, tc.wantNext, watch.NextPollAt, time.Minute)
			require.True(t, watch.PolledAt.IsZero(), "a failed read covers nothing")

			worker.pollOnce(ctx, tc.wantNext.Add(-time.Second))
			require.Equal(t, 1, fake.callCount(), "no read before the retry")
			// The retry may sit past wantNext by the time the pass took, so the
			// read is expected a second later.
			worker.pollOnce(ctx, tc.wantNext.Add(time.Second))
			require.Equal(t, 2, fake.callCount(), "a read at the retry")
		})
	}
}

// A done child and a pull request with activity are delivered one per turn,
// in the order of the events, and the delivery of the pull request reads
// nothing: the poller read it before.
func TestWakeupPullRequestAfterChild(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	coordinator := f.createWakeupChat(t)
	child := f.createChildAgent(t, coordinator, "child", database.ChatStatusWaiting)
	events := append(childDoneEvents(child), pullRequestEvents(pullRequestEventKinds, testHeadSHA, gitprovider.CheckStatePending)...)
	wakeup := f.insertWakeup(t, coordinator, forkdb.InsertChatWakeupParams{
		Kind: forkdb.ChatWakeupKindEvents,
	}, events...)
	worker := f.newArchiveWorker(t, nil, nil, nil)
	fake := &fakePullRequestActivity{activity: openPullRequest(gitprovider.CheckStatePending)}
	fake.activity.State = gitprovider.PRStateClosed
	worker.server.forkPullRequestActivity = fake.fetch

	now := wakeupTestSlot.Add(time.Second)
	worker.pollAndWake(ctx, now)
	require.Len(t, f.wakeMessages(t, coordinator, wakeup.Prompt), 1)
	require.Equal(t, []string{child.ID.String()}, f.deliveredWatches(t, wakeup.ID))
	require.Equal(t, 1, fake.callCount())
	got := f.wakeup(t, wakeup.ID)
	require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)

	// The fired pull request is due at once, before the run time.
	forceExecutionState(t, f, coordinator.ID, database.ChatStatusWaiting, false)
	worker.wakeupOnce(ctx, now.Add(time.Second))
	require.Equal(t, 1, fake.callCount())
	messages := f.wakeMessages(t, coordinator, wakeup.Prompt)
	require.Len(t, messages, 2)
	require.True(t, strings.HasSuffix(messages[1], "\n- state: closed"), messages[1])
	require.Equal(t, []string{child.ID.String(), testPullRequestURL}, f.deliveredWatches(t, wakeup.ID))
	require.Equal(t, forkdb.ChatWakeupStatusCompleted, f.wakeup(t, wakeup.ID).Status)
}

// A busy chat delays the delivery of a fired pull request. The poller reads
// the fired watch on, so the message reports what happened until its last
// read, not only what fired it, and the chat still gets one message.
func TestWakeupPullRequestFiredTextStaysFresh(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := f.createWakeupChat(t)
	wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
		Kind: forkdb.ChatWakeupKindEvents,
	}, pullRequestEvents(pullRequestEventKinds, testHeadSHA, gitprovider.CheckStatePending)...)
	worker := f.newArchiveWorker(t, nil, nil, nil)
	first := gitprovider.PullRequestEvent{ID: 1, Author: "alice", URL: testPullRequestURL + "#issuecomment-1", CreatedAt: wakeupTestSlot.Add(-time.Minute)}
	activity := openPullRequest(gitprovider.CheckStatePending)
	activity.Comments = []gitprovider.PullRequestEvent{first}
	fake := &fakePullRequestActivity{activity: activity}
	worker.server.forkPullRequestActivity = fake.fetch
	forceExecutionState(t, f, chat.ID, database.ChatStatusRunning, false)

	now := wakeupTestSlot.Add(time.Second)
	worker.pollAndWake(ctx, now)
	require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt), "a busy chat gets nothing yet")

	// The pull request gets another comment and merges while the chat is
	// busy.
	second := gitprovider.PullRequestEvent{ID: 2, Author: "bob", URL: testPullRequestURL + "#issuecomment-2", CreatedAt: wakeupTestSlot.Add(30 * time.Second)}
	activity.Comments = []gitprovider.PullRequestEvent{first, second}
	activity.State = gitprovider.PRStateMerged
	fake.set(activity, nil)
	now = now.Add(pullRequestPollInterval + time.Second)
	worker.pollAndWake(ctx, now)
	require.Equal(t, 2, fake.callCount(), "the fired watch is read again")
	require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))

	forceExecutionState(t, f, chat.ID, database.ChatStatusWaiting, false)
	worker.wakeupOnce(ctx, now.Add(time.Second))
	messages := f.wakeMessages(t, chat, wakeup.Prompt)
	require.Len(t, messages, 1)
	require.Contains(t, messages[0], first.URL)
	require.Contains(t, messages[0], second.URL)
	require.Contains(t, messages[0], "- state: merged")
	require.Equal(t, []string{testPullRequestURL}, f.deliveredWatches(t, wakeup.ID))
	require.Equal(t, forkdb.ChatWakeupStatusCompleted, f.wakeup(t, wakeup.ID).Status)

	// A delivered watch is not read again.
	worker.pollAndWake(ctx, now.Add(2*pullRequestPollInterval))
	require.Equal(t, 2, fake.callCount())
	require.Len(t, f.wakeMessages(t, chat, wakeup.Prompt), 1)
}

// A watch that fired while the chat was busy waits at the final poll for
// the read through the expiry, so the message reports what happened until
// the expiry and not only until the read before.
func TestWakeupPullRequestFinalPollWaitsForFiredRead(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := f.createWakeupChat(t)
	expiresAt := wakeupTestSlot.Add(30 * time.Second)
	wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
		Kind:      forkdb.ChatWakeupKindEvents,
		ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
	}, pullRequestEvents([]string{"comment"}, testHeadSHA, gitprovider.CheckStatePending)...)
	worker := f.newArchiveWorker(t, nil, nil, nil)
	first := gitprovider.PullRequestEvent{ID: 1, Author: "alice", URL: testPullRequestURL + "#issuecomment-1", CreatedAt: wakeupTestSlot.Add(-time.Minute)}
	activity := openPullRequest(gitprovider.CheckStatePending)
	activity.Comments = []gitprovider.PullRequestEvent{first}
	fake := &fakePullRequestActivity{activity: activity}
	worker.server.forkPullRequestActivity = fake.fetch
	forceExecutionState(t, f, chat.ID, database.ChatStatusRunning, false)

	worker.pollAndWake(ctx, wakeupTestSlot.Add(time.Second))
	require.Equal(t, 1, fake.callCount())
	require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt), "a busy chat gets nothing yet")

	// Another comment arrives before the expiry. The chat waits again
	// after the expiry, and the waker runs before the poller.
	second := gitprovider.PullRequestEvent{ID: 2, Author: "bob", URL: testPullRequestURL + "#issuecomment-2", CreatedAt: expiresAt.Add(-5 * time.Second)}
	activity.Comments = []gitprovider.PullRequestEvent{first, second}
	fake.set(activity, nil)
	forceExecutionState(t, f, chat.ID, database.ChatStatusWaiting, false)
	worker.wakeupOnce(ctx, expiresAt.Add(time.Second))
	require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt), "the final poll waits for the read through the expiry")
	require.Equal(t, forkdb.ChatWakeupStatusActive, f.wakeup(t, wakeup.ID).Status)

	worker.pollAndWake(ctx, expiresAt.Add(time.Minute))
	require.Equal(t, 2, fake.callCount())
	messages := f.wakeMessages(t, chat, wakeup.Prompt)
	require.Len(t, messages, 1)
	require.Contains(t, messages[0], first.URL)
	require.Contains(t, messages[0], second.URL)
	got := f.wakeup(t, wakeup.ID)
	require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
	require.Equal(t, "done", got.StatusReason.String)
}

// A final poll that delivers a done child reads the pull request once more
// after that turn, and reports only what happened until the expiry.
func TestWakeupFinalPollAfterChild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		closedAt    time.Duration
		wantMessage bool
		wantReason  string
	}{
		{name: "ClosedBeforeExpiry", closedAt: -time.Minute, wantMessage: true, wantReason: "done"},
		{name: "ClosedAfterExpiry", closedAt: time.Second, wantReason: "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			coordinator := f.createWakeupChat(t)
			child := f.createChildAgent(t, coordinator, "child", database.ChatStatusWaiting)
			events := append(childDoneEvents(child), pullRequestEvents([]string{"closed"}, testHeadSHA, gitprovider.CheckStatePending)...)
			// insertWakeup schedules the run at wakeupTestSlot, so this is the
			// final poll.
			wakeup := f.insertWakeup(t, coordinator, forkdb.InsertChatWakeupParams{
				Kind:      forkdb.ChatWakeupKindEvents,
				ExpiresAt: sql.NullTime{Time: wakeupTestSlot, Valid: true},
			}, events...)
			worker := f.newArchiveWorker(t, nil, nil, nil)
			closed := openPullRequest(gitprovider.CheckStatePending)
			closed.State, closed.ClosedAt = gitprovider.PRStateClosed, wakeupTestSlot.Add(tc.closedAt)
			fake := &fakePullRequestActivity{}
			fake.set(closed, nil)
			worker.server.forkPullRequestActivity = fake.fetch

			worker.pollAndWake(ctx, wakeupTestSlot.Add(time.Second))
			require.Equal(t, []string{child.ID.String()}, f.deliveredWatches(t, wakeup.ID))
			got := f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)

			forceExecutionState(t, f, coordinator.ID, database.ChatStatusWaiting, false)
			worker.pollAndWake(ctx, got.NextRunAt.Time.Add(time.Second))
			require.Equal(t, 1, fake.callCount(), "the read through the expiry is the last")
			messages := f.wakeMessages(t, coordinator, wakeup.Prompt)
			if tc.wantMessage {
				require.Len(t, messages, 2)
				require.True(t, strings.HasSuffix(messages[1], "\n- state: closed"), messages[1])
			} else {
				require.Len(t, messages, 1)
			}
			got = f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
			require.Equal(t, tc.wantReason, got.StatusReason.String)
		})
	}
}

// A pull request with activity pauses a wake-up at the daily run cap instead
// of sending.
func TestWakeupPullRequestCap(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := f.createWakeupChat(t)
	wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
		Kind: forkdb.ChatWakeupKindEvents,
	}, pullRequestEvents([]string{"closed"}, testHeadSHA, gitprovider.CheckStatePending)...)
	f.seedDeliveredRuns(t, wakeup, maxChatWakeupRunsPerDay, wakeupTestSlot.Add(-time.Hour))
	worker := f.newArchiveWorker(t, nil, nil, nil)
	enqueuer := useFakeEnqueuer(worker)
	fake := &fakePullRequestActivity{activity: openPullRequest(gitprovider.CheckStatePending)}
	fake.activity.State = gitprovider.PRStateMerged
	worker.server.forkPullRequestActivity = fake.fetch

	worker.pollAndWake(ctx, wakeupTestSlot.Add(time.Second))
	require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))
	require.NotContains(t, f.deliveredWatches(t, wakeup.ID), testPullRequestURL)
	got := f.wakeup(t, wakeup.ID)
	require.Equal(t, forkdb.ChatWakeupStatusPaused, got.Status)
	require.Equal(t, wakeupReasonDailyRunCap, got.StatusReason.String)
	requireWakeupPausedNotification(t, enqueuer.Sent(), chat, wakeupReasonDailyRunCap)
}

// A watch whose next poll would land after its expiry polls once more at the
// expiry, then completes. That poll runs late here, and reports only what
// happened until the expiry.
func TestWakeupPullRequestPollsUntilExpiry(t *testing.T) {
	t.Parallel()
	expiresAt := wakeupTestSlot.Add(30 * time.Second)
	merged := func(at time.Time) func(*gitprovider.PullRequestActivity) {
		return func(a *gitprovider.PullRequestActivity) { a.State, a.ClosedAt = gitprovider.PRStateMerged, at }
	}
	for _, tc := range []struct {
		name        string
		on          []string
		final       func(*gitprovider.PullRequestActivity)
		wantMessage bool
		wantReason  string
	}{
		{name: "ActivityAtLastPoll", on: []string{"closed"}, final: merged(expiresAt.Add(-5 * time.Second)), wantMessage: true, wantReason: "done"},
		{name: "NothingAtLastPoll", on: []string{"closed"}, final: func(*gitprovider.PullRequestActivity) {}, wantReason: "expired"},
		{name: "MergedAfterExpiry", on: []string{"closed"}, final: merged(expiresAt.Add(30 * time.Second)), wantReason: "expired"},
		{name: "ReviewAfterExpiry", on: []string{"review"}, final: func(a *gitprovider.PullRequestActivity) {
			a.Reviews = []gitprovider.PullRequestEvent{{ID: 1, Author: "alice", State: "approved", URL: testPullRequestURL + "#pullrequestreview-1", CreatedAt: expiresAt.Add(30 * time.Second)}}
		}, wantReason: "expired"},
		{name: "ChecksSettleAfterExpiry", on: []string{"checks"}, final: func(a *gitprovider.PullRequestActivity) {
			a.Checks = gitprovider.CheckSummary{State: gitprovider.CheckStateSuccess, Total: 3, UpdatedAt: expiresAt.Add(30 * time.Second)}
		}, wantReason: "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := f.createWakeupChat(t)
			wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
				Kind:      forkdb.ChatWakeupKindEvents,
				ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
			}, pullRequestEvents(tc.on, testHeadSHA, gitprovider.CheckStatePending)...)
			worker := f.newArchiveWorker(t, nil, nil, nil)
			fake := &fakePullRequestActivity{activity: openPullRequest(gitprovider.CheckStatePending)}
			worker.server.forkPullRequestActivity = fake.fetch

			worker.pollAndWake(ctx, wakeupTestSlot.Add(time.Second))
			got := f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
			require.True(t, expiresAt.Equal(got.NextRunAt.Time), "next run %s", got.NextRunAt.Time)
			watch := f.pullRequestWatch(t, wakeup.ID)
			require.True(t, expiresAt.Equal(watch.NextPollAt), "next poll %s", watch.NextPollAt)

			final := openPullRequest(gitprovider.CheckStatePending)
			tc.final(&final)
			fake.set(final, nil)
			worker.pollAndWake(ctx, expiresAt.Add(time.Minute))
			require.Equal(t, 2, fake.callCount())
			// The read through the expiry is the last.
			worker.pollOnce(ctx, expiresAt.Add(time.Hour))
			require.Equal(t, 2, fake.callCount())
			if tc.wantMessage {
				require.Len(t, f.wakeMessages(t, chat, wakeup.Prompt), 1)
			} else {
				require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))
			}
			got = f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
			require.Equal(t, tc.wantReason, got.StatusReason.String)
		})
	}
}

// A final poll waits for a read through the expiry that failed, until
// pullRequestFinalRetryWindow after the expiry, and the retry reports what
// happened until the expiry.
func TestWakeupPullRequestFinalPollRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		retryAfter time.Duration
		wantRetry  bool
	}{
		{name: "WithinWindow", retryAfter: 10 * time.Minute, wantRetry: true},
		{name: "PastWindow", retryAfter: pullRequestFinalRetryWindow + time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := f.createWakeupChat(t)
			// insertWakeup schedules the run at wakeupTestSlot, so this is the
			// final poll.
			expiresAt := wakeupTestSlot
			wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
				Kind:      forkdb.ChatWakeupKindEvents,
				ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
			}, pullRequestEvents([]string{"closed"}, testHeadSHA, gitprovider.CheckStatePending)...)
			worker := f.newArchiveWorker(t, nil, nil, nil)
			retryAt := expiresAt.Add(tc.retryAfter)
			fake := &fakePullRequestActivity{err: &gitprovider.RateLimitError{RetryAfter: retryAt}}
			worker.server.forkPullRequestActivity = fake.fetch

			worker.pollAndWake(ctx, expiresAt.Add(time.Second))
			got := f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
			// The waker adds the time the pass took to its delivery time.
			require.WithinDuration(t, expiresAt.Add(time.Second+eventsPollInterval), got.NextRunAt.Time, time.Minute)
			require.Equal(t, retryAt.UTC(), f.pullRequestWatch(t, wakeup.ID).NextPollAt.UTC())
			if !tc.wantRetry {
				worker.pollAndWake(ctx, expiresAt.Add(pullRequestFinalRetryWindow))
				got = f.wakeup(t, wakeup.ID)
				require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
				require.Equal(t, "expired", got.StatusReason.String)
				require.Equal(t, 1, fake.callCount())
				return
			}

			merged := openPullRequest(gitprovider.CheckStatePending)
			merged.State, merged.ClosedAt = gitprovider.PRStateMerged, expiresAt.Add(-time.Minute)
			fake.set(merged, nil)
			worker.pollAndWake(ctx, retryAt.Add(time.Second))
			require.Len(t, f.wakeMessages(t, chat, wakeup.Prompt), 1)
			got = f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
			require.Equal(t, "done", got.StatusReason.String)
		})
	}
}

// A final poll whose read fails because the provider auth is invalid
// retries inside the final retry window of the expiry, not past it: the
// waker stops waiting for a read past that window.
func TestWakeupPullRequestFinalPollAuthInvalid(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := f.createWakeupChat(t)
	// insertWakeup schedules the run at wakeupTestSlot, so this is the
	// final poll.
	expiresAt := wakeupTestSlot
	wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
		Kind:      forkdb.ChatWakeupKindEvents,
		ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
	}, pullRequestEvents(pullRequestEventKinds, testHeadSHA, gitprovider.CheckStatePending)...)
	worker := f.newArchiveWorker(t, nil, nil, nil)
	authErr := xerrors.Errorf("read pull request: the chat owner's link to the GitHub external auth provider %q is invalid or was revoked: re-link it in Coder: %w", "github", gitprovider.ErrGitHubAuthInvalid)
	fake := &fakePullRequestActivity{err: authErr}
	worker.server.forkPullRequestActivity = fake.fetch

	worker.pollAndWake(ctx, expiresAt.Add(time.Second))
	require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))
	require.Equal(t, forkdb.ChatWakeupStatusActive, f.wakeup(t, wakeup.ID).Status)
	// The auth retry lands past the expiry, so the watch behaves like any
	// other failed read: it retries after pullRequestErrorRetry, which the
	// final retry window covers.
	watch := f.pullRequestWatch(t, wakeup.ID)
	require.WithinDuration(t, expiresAt.Add(time.Second).Add(pullRequestErrorRetry), watch.NextPollAt, time.Minute)
	require.True(t, watch.NextPollAt.After(expiresAt.Add(time.Second)), "the retry never lands at or before the pass")
	require.True(t, watch.PolledAt.IsZero(), "a failed read covers nothing")

	// The retry reads through the expiry and delivers the activity.
	merged := openPullRequest(gitprovider.CheckStatePending)
	merged.State, merged.ClosedAt = gitprovider.PRStateMerged, expiresAt.Add(-time.Minute)
	fake.set(merged, nil)
	worker.pollAndWake(ctx, watch.NextPollAt.Add(time.Second))
	require.Len(t, f.wakeMessages(t, chat, wakeup.Prompt), 1)
	got := f.wakeup(t, wakeup.ID)
	require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
	require.Equal(t, "done", got.StatusReason.String)
}

// A shared read of one pull request as one owner covers watches whose
// wake-ups differ in expiry: a near-expiry watch retries like any other
// failed read, and one without an expiry keeps the hour-long auth retry.
func TestWakeupPullRequestAuthInvalidSharedRead(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := f.createWakeupChat(t)
	// The first inserted watch is the first row of the claim, and its
	// wake-up has no expiry: it takes the hour-long auth retry, while the
	// watch of the near-expiry wake-up behaves like any other failed read.
	first := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
		Kind: forkdb.ChatWakeupKindEvents,
	}, pullRequestEvents(pullRequestEventKinds, testHeadSHA, gitprovider.CheckStatePending)...)
	expiresAt := wakeupTestSlot
	expiring := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
		Kind:      forkdb.ChatWakeupKindEvents,
		ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
	}, pullRequestEvents(pullRequestEventKinds, testHeadSHA, gitprovider.CheckStatePending)...)
	worker := f.newArchiveWorker(t, nil, nil, nil)
	authErr := xerrors.Errorf("read pull request: the chat owner's link to the GitHub external auth provider %q is invalid or was revoked: re-link it in Coder: %w", "github", gitprovider.ErrGitHubAuthInvalid)
	fake := &fakePullRequestActivity{err: authErr}
	worker.server.forkPullRequestActivity = fake.fetch

	worker.pollAndWake(ctx, expiresAt.Add(time.Second))
	require.Empty(t, f.wakeMessages(t, chat, expiring.Prompt))
	watch := f.pullRequestWatch(t, expiring.ID)
	// The expiry is near, so the watch behaves like any other failed read:
	// it retries after pullRequestErrorRetry, which the final retry window
	// covers.
	require.WithinDuration(t, expiresAt.Add(time.Second).Add(pullRequestErrorRetry), watch.NextPollAt, time.Minute)
	require.True(t, watch.NextPollAt.After(expiresAt.Add(time.Second)), "the retry never lands at or before the pass")
	require.True(t, watch.PolledAt.IsZero(), "a failed read covers nothing")
	// The other wake-up has no expiry, so its watch takes the hour-long
	// auth retry: a re-link that lands within the hour is picked up then.
	early := f.pullRequestWatchOfWakeup(t, first.ID)
	require.WithinDuration(t, expiresAt.Add(time.Second).Add(pullRequestAuthRetry), early.NextPollAt, time.Second)
}

// A done child counts at a final poll that runs on time, but not at one that
// runs well after the expiry, when the child may have finished after it.
func TestWakeupFinalPollChildren(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		late             time.Duration
		doneBeforeExpiry bool
		wantMessage      bool
		wantReason       string
	}{
		{name: "OnTime", late: time.Second, wantMessage: true, wantReason: "done"},
		{name: "Late", late: time.Minute, wantReason: "expired"},
		// The turn of another child can keep the chat busy past the cutoff.
		{name: "LateDoneBeforeExpiry", late: time.Minute, doneBeforeExpiry: true, wantMessage: true, wantReason: "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := f.createWakeupChat(t)
			child := f.createChildAgent(t, chat, "child", database.ChatStatusWaiting)
			if tc.doneBeforeExpiry {
				_, err := f.sqlDB.ExecContext(ctx, "UPDATE chats SET updated_at = $1 WHERE id = $2", wakeupTestSlot.Add(-time.Minute), child.ID)
				require.NoError(t, err)
			}
			// insertWakeup schedules the run at wakeupTestSlot, so this is the
			// final poll.
			wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
				Kind:      forkdb.ChatWakeupKindEvents,
				ExpiresAt: sql.NullTime{Time: wakeupTestSlot, Valid: true},
			}, childDoneEvents(child)...)
			worker := f.newArchiveWorker(t, nil, nil, nil)

			worker.wakeupOnce(ctx, wakeupTestSlot.Add(tc.late))
			if tc.wantMessage {
				require.Len(t, f.wakeMessages(t, chat, wakeup.Prompt), 1)
			} else {
				require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))
			}
			got := f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
			require.Equal(t, tc.wantReason, got.StatusReason.String)
		})
	}
}

// A pull request wake-up that is claimed after its expiry because it missed
// the poll before still reads what happened until the expiry.
func TestWakeupPullRequestMissedTickBeforeExpiry(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := f.createWakeupChat(t)
	// insertWakeup schedules the run at wakeupTestSlot, before the expiry.
	expiresAt := wakeupTestSlot.Add(time.Minute)
	wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
		Kind:      forkdb.ChatWakeupKindEvents,
		ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
	}, pullRequestEvents([]string{"closed"}, testHeadSHA, gitprovider.CheckStatePending)...)
	worker := f.newArchiveWorker(t, nil, nil, nil)
	merged := openPullRequest(gitprovider.CheckStatePending)
	merged.State, merged.ClosedAt = gitprovider.PRStateMerged, expiresAt.Add(-time.Second)
	fake := &fakePullRequestActivity{}
	fake.set(merged, nil)
	worker.server.forkPullRequestActivity = fake.fetch

	worker.pollAndWake(ctx, expiresAt.Add(time.Second))
	require.Len(t, f.wakeMessages(t, chat, wakeup.Prompt), 1)
	got := f.wakeup(t, wakeup.ID)
	require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
	require.Equal(t, "done", got.StatusReason.String)
}

// A final poll whose send fails transiently is retried, and the retry
// delivers what the final poll found, although it runs well after the expiry.
func TestWakeupFinalSendRetry(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"PullRequest", "Child"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := f.createWakeupChat(t)
			events := pullRequestEvents([]string{"closed"}, testHeadSHA, gitprovider.CheckStatePending)
			if name == "Child" {
				events = childDoneEvents(f.createChildAgent(t, chat, "child", database.ChatStatusWaiting))
			}
			// insertWakeup schedules the run at wakeupTestSlot, so this is
			// the final poll.
			wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
				Kind:      forkdb.ChatWakeupKindEvents,
				ExpiresAt: sql.NullTime{Time: wakeupTestSlot, Valid: true},
			}, events...)
			worker := f.newArchiveWorker(t, nil, nil, nil)
			merged := openPullRequest(gitprovider.CheckStatePending)
			merged.State, merged.ClosedAt = gitprovider.PRStateMerged, wakeupTestSlot.Add(-time.Minute)
			fake := &fakePullRequestActivity{}
			fake.set(merged, nil)
			worker.server.forkPullRequestActivity = fake.fetch
			var hookDown atomic.Bool
			hookDown.Store(true)
			useUserPromptHook(t, worker, func(rw http.ResponseWriter) {
				if hookDown.Load() {
					rw.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = rw.Write([]byte(`{}`))
			})

			failedAt := wakeupTestSlot.Add(time.Second)
			worker.pollAndWake(ctx, failedAt)
			require.Empty(t, f.wakeMessages(t, chat, wakeup.Prompt))
			got := f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
			// The worker adds the time it has taken since the claim.
			require.WithinDuration(t, failedAt.Add(pullRequestErrorRetry), got.NextRunAt.Time, time.Minute)

			hookDown.Store(false)
			worker.pollAndWake(ctx, got.NextRunAt.Time.Add(time.Second))
			require.Len(t, f.wakeMessages(t, chat, wakeup.Prompt), 1)
			got = f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
			require.Equal(t, "done", got.StatusReason.String)
		})
	}
}

package agentapi_test

// This file is fork code: it tests that the process events of an agent fire
// the process watches of the fork-chat-wakeups experiment.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"
	"google.golang.org/protobuf/types/known/timestamppb"

	"cdr.dev/slog/v3/sloggers/slogtest"
	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/agentapi"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

func TestReportChatProcessEvents(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, _ := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	authzDB := dbauthz.New(db, rbac.NewAuthorizer(prometheus.NewRegistry()), logger, coderdtest.AccessControlStorePointer())
	mClock := quartz.NewMock(t)

	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	now := dbtime.Now()
	wakeup, err := fdb.InsertChatWakeup(ctx, forkdb.InsertChatWakeupParams{
		ID:        uuid.New(),
		ChatID:    chat.ID,
		CreatedBy: chat.OwnerID,
		Source:    "wait_for_events",
		Kind:      forkdb.ChatWakeupKindEvents,
		Prompt:    "continue",
		Timezone:  "UTC",
		Status:    forkdb.ChatWakeupStatusActive,
		NextRunAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		CreatedAt: now,
		UpdatedAt: now,
	})
	require.NoError(t, err)
	agentID := uuid.New()
	watch, err := fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
		ID:        uuid.New(),
		WakeupID:  wakeup.ID,
		Kind:      forkdb.ChatWakeupWatchKindProcess,
		AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
		ProcessID: sql.NullString{String: "watched", Valid: true},
		Spec:      json.RawMessage(`{}`),
		CreatedAt: now,
	})
	require.NoError(t, err)
	getWatch := func() forkdb.ChatWakeupWatch {
		t.Helper()
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
		require.NoError(t, err)
		require.Len(t, watches, 1)
		return watches[0]
	}

	newAPI := func(events *agentapi.ForkChatProcessEvents) *agentapi.API {
		return agentapi.New(agentapi.Options{
			AgentID:               agentID,
			AuthenticatedCtx:      ctx,
			Log:                   logger,
			Clock:                 mClock,
			Database:              authzDB,
			ForkChatProcessEvents: events,
		}, database.Workspace{}, database.WorkspaceAgent{ID: agentID})
	}
	exitedAt := now.Add(-time.Minute)
	exit := func(processID string) *agentproto.ReportChatProcessEventsRequest {
		return &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
			ChatId:    chat.ID.String(),
			ProcessId: processID,
			Kind: &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{
				ExitCode:   3,
				OutputTail: "bye\n",
			}},
			At: timestamppb.New(exitedAt),
		}}}
	}

	// With the experiment off, the events are acked without a write.
	resp, err := newAPI(nil).ReportChatProcessEvents(ctx, exit("watched"))
	require.NoError(t, err)
	require.WithinDuration(t, mClock.Now(), resp.GetAckedAt().AsTime(), time.Microsecond)
	_, err = newAPI(nil).ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{LastAckedAt: timestamppb.New(mClock.Now())})
	require.NoError(t, err)
	require.Equal(t, watch, getWatch())

	poked := make(chan uuid.UUID, 10)
	api := newAPI(&agentapi.ForkChatProcessEvents{Poke: func(chatID uuid.UUID) { poked <- chatID }})
	reportedAt := func() time.Time {
		t.Helper()
		var spec struct {
			ReportedAt time.Time `json:"reported_at"`
		}
		require.NoError(t, json.Unmarshal(getWatch().Spec, &spec))
		return spec.ReportedAt
	}

	// A report without events and without last_acked_at, the first of a
	// connection, certifies nothing: the agent read its queue before any
	// time of coderd that it knows.
	resp, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{})
	require.NoError(t, err)
	require.WithinDuration(t, mClock.Now(), resp.GetAckedAt().AsTime(), time.Microsecond)
	require.Equal(t, watch, getWatch())

	// With last_acked_at it records that time, not the time of receipt,
	// and pokes nobody.
	mClock.Advance(10 * time.Second).MustWait(ctx)
	lastAcked := resp.GetAckedAt()
	resp, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{LastAckedAt: lastAcked})
	require.NoError(t, err)
	require.WithinDuration(t, mClock.Now(), resp.GetAckedAt().AsTime(), time.Microsecond)
	require.WithinDuration(t, lastAcked.AsTime(), reportedAt(), time.Microsecond)
	reported := getWatch()
	require.False(t, reported.FiredAt.Valid)
	require.Empty(t, poked)

	// A last_acked_at after the time of receipt is cut to it.
	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{LastAckedAt: timestamppb.New(mClock.Now().Add(time.Hour))})
	require.NoError(t, err)
	require.WithinDuration(t, mClock.Now(), reportedAt(), time.Microsecond)
	watch = getWatch()

	// An exit that no watch waits for changes nothing and pokes nobody.
	_, err = api.ReportChatProcessEvents(ctx, exit("unwatched"))
	require.NoError(t, err)
	require.Equal(t, watch, getWatch())
	require.Empty(t, poked)

	// The exit of the watched process fires its watch and pokes its chat.
	_, err = api.ReportChatProcessEvents(ctx, exit("watched"))
	require.NoError(t, err)
	fired := getWatch()
	require.True(t, fired.FiredAt.Valid)
	require.WithinDuration(t, mClock.Now(), fired.FiredAt.Time, time.Millisecond)
	var payload forkdb.ChatProcessFired
	require.NoError(t, json.Unmarshal(fired.FiredPayload.RawMessage, &payload))
	require.NotNil(t, payload.Exit)
	require.Equal(t, 3, payload.Exit.Code)
	require.Equal(t, "bye\n", payload.Exit.Tail)
	require.WithinDuration(t, exitedAt, payload.Exit.At, time.Millisecond)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))
	require.Empty(t, poked)

	// A resent batch, after a lost ack, keeps the first fire time.
	mClock.Advance(time.Minute).MustWait(ctx)
	_, err = api.ReportChatProcessEvents(ctx, exit("watched"))
	require.NoError(t, err)
	require.Equal(t, fired.FiredAt, getWatch().FiredAt)
}

// The exit of a shell that left processes behind keeps that fact, and the
// later end of its job changes nothing (#861). The first report fails after
// it fired the watch: it still pokes the chat, since the agent sends the
// batch again and that fires nothing. The output is stored without the
// secret answers of the chat, or withheld when they cannot be read.
func TestReportChatProcessEventsShellExit(t *testing.T) {
	t.Parallel()

	const value = "s3cr3t-value"
	for name, wantTail := range map[string]string{
		"Scrubbed":  "token {{secret:ask}}\n",
		"ReadFails": forkdb.ChatProcessOutputWithheld,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			db, _ := dbtestutil.NewDB(t)
			fdb, err := forkdb.From(db)
			require.NoError(t, err)
			chat := dbgen.Chat(t, db, database.Chat{
				OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
				OwnerID:           dbgen.User(t, db, database.User{}).ID,
				LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
			})
			now := dbtime.Now()
			wakeup, err := fdb.InsertChatWakeup(ctx, forkdb.InsertChatWakeupParams{
				ID: uuid.New(), ChatID: chat.ID, CreatedBy: chat.OwnerID, Source: "wait_for_events",
				Kind: forkdb.ChatWakeupKindEvents, Prompt: "continue", Timezone: "UTC", Status: forkdb.ChatWakeupStatusActive,
				NextRunAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
				ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
				CreatedAt: now, UpdatedAt: now,
			})
			require.NoError(t, err)
			agentID := uuid.New()
			_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
				ID: uuid.New(), WakeupID: wakeup.ID, Kind: forkdb.ChatWakeupWatchKindProcess,
				AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
				ProcessID: sql.NullString{String: "job", Valid: true},
				Spec:      json.RawMessage(`{}`), CreatedAt: now,
			})
			require.NoError(t, err)
			poked := make(chan uuid.UUID, 10)
			api := agentapi.New(agentapi.Options{
				AgentID: agentID, AuthenticatedCtx: ctx, Database: db,
				Log:   slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
				Clock: quartz.NewMock(t),
				ForkChatProcessEvents: &agentapi.ForkChatProcessEvents{
					Poke: func(chatID uuid.UUID) { poked <- chatID },
					Scrub: func(context.Context, uuid.UUID) (func(string) string, error) {
						if name == "ReadFails" {
							return nil, xerrors.New("answers unavailable")
						}
						return func(text string) string { return strings.ReplaceAll(text, value, "{{secret:ask}}") }, nil
					},
				},
			}, database.Workspace{}, database.WorkspaceAgent{ID: agentID})
			exit := func(processID string, descendants bool) *agentproto.ReportChatProcessEventsRequest_Event {
				return &agentproto.ReportChatProcessEventsRequest_Event{
					ChatId: chat.ID.String(), ProcessId: processID, At: timestamppb.New(now),
					Kind: &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{
						ExitCode: 3, OutputTail: "token " + value + "\n", DescendantsRunning: descendants,
					}},
				}
			}

			// Postgres refuses the second process ID.
			_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{
				Events: []*agentproto.ReportChatProcessEventsRequest_Event{exit("job", true), exit("\xff", false)},
			})
			require.Error(t, err)
			require.Len(t, poked, 1)

			_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{
				Events: []*agentproto.ReportChatProcessEventsRequest_Event{exit("job", true), exit("job", false)},
			})
			require.NoError(t, err)
			require.Len(t, poked, 1)
			watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
			require.NoError(t, err)
			require.Len(t, watches, 1)
			var fired forkdb.ChatProcessFired
			require.NoError(t, json.Unmarshal(watches[0].FiredPayload.RawMessage, &fired))
			require.NotNil(t, fired.Exit)
			require.True(t, fired.Exit.DescendantsRunning)
			require.Equal(t, wantTail, fired.Exit.Tail)
		})
	}
}

// A resent output match, after a lost ack, fires nothing, so it does not
// count against the output_max_events of the watch, and a later match
// fires it again. An output event that no open watch takes lines for is
// named in the response, so the agent stops its output watch.
func TestReportChatProcessEventsOutputResent(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, _ := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	authzDB := dbauthz.New(db, rbac.NewAuthorizer(prometheus.NewRegistry()), logger, coderdtest.AccessControlStorePointer())
	mClock := quartz.NewMock(t)

	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	now := dbtime.Now()
	wakeup, err := fdb.InsertChatWakeup(ctx, forkdb.InsertChatWakeupParams{
		ID:        uuid.New(),
		ChatID:    chat.ID,
		CreatedBy: chat.OwnerID,
		Source:    "wait_for_events",
		Kind:      forkdb.ChatWakeupKindEvents,
		Prompt:    "continue",
		Timezone:  "UTC",
		Status:    forkdb.ChatWakeupStatusActive,
		NextRunAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		CreatedAt: now,
		UpdatedAt: now,
	})
	require.NoError(t, err)
	agentID := uuid.New()
	_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
		ID:        uuid.New(),
		WakeupID:  wakeup.ID,
		Kind:      forkdb.ChatWakeupWatchKindProcess,
		AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
		ProcessID: sql.NullString{String: "watched", Valid: true},
		Spec:      json.RawMessage(`{"output_pattern": "ERR", "output_max_events": 5}`),
		CreatedAt: now,
	})
	require.NoError(t, err)
	getWatch := func() forkdb.ChatWakeupWatch {
		t.Helper()
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
		require.NoError(t, err)
		require.Len(t, watches, 1)
		return watches[0]
	}
	poked := make(chan uuid.UUID, 10)
	api := agentapi.New(agentapi.Options{
		AgentID:               agentID,
		AuthenticatedCtx:      ctx,
		Log:                   logger,
		Clock:                 mClock,
		Database:              authzDB,
		ForkChatProcessEvents: &agentapi.ForkChatProcessEvents{Poke: func(chatID uuid.UUID) { poked <- chatID }},
	}, database.Workspace{}, database.WorkspaceAgent{ID: agentID})
	event := func(wakeupID uuid.UUID, at time.Time, lines ...string) *agentproto.ReportChatProcessEventsRequest_Event {
		return &agentproto.ReportChatProcessEventsRequest_Event{
			ChatId:    chat.ID.String(),
			ProcessId: "watched",
			Kind: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch_{OutputMatch: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch{
				Lines:    lines,
				Matched:  int32(len(lines)), //nolint:gosec // A test sends a few lines.
				WakeupId: wakeupID.String(),
			}},
			At: timestamppb.New(at),
		}
	}
	match := func(at time.Time, lines ...string) *agentproto.ReportChatProcessEventsRequest {
		return &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{event(wakeup.ID, at, lines...)}}
	}
	var payload forkdb.ChatProcessFired

	resp, err := api.ReportChatProcessEvents(ctx, match(now, "ERR a"))
	require.NoError(t, err)
	require.Empty(t, resp.GetClosedOutputEvents())
	first := getWatch()
	require.NoError(t, json.Unmarshal(first.FiredPayload.RawMessage, &payload))
	require.Equal(t, 1, payload.Matched)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))

	// The agent sends the batch again: nothing changes and nobody is poked.
	// The watch still takes lines, so the event is not closed.
	resp, err = api.ReportChatProcessEvents(ctx, match(now, "ERR a"))
	require.NoError(t, err)
	require.Empty(t, resp.GetClosedOutputEvents())
	require.Equal(t, first, getWatch())
	require.Empty(t, poked)

	// A later match adds up. A match for a wake-up without a watch is
	// closed.
	resp, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{
		event(wakeup.ID, now.Add(time.Second), "ERR b"),
		event(uuid.New(), now.Add(time.Second), "ERR b"),
	}})
	require.NoError(t, err)
	require.Equal(t, []int32{1}, resp.GetClosedOutputEvents())
	require.NoError(t, json.Unmarshal(getWatch().FiredPayload.RawMessage, &payload))
	require.Equal(t, 2, payload.Matched)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))

	// After the exit of the process, its watch takes no more lines.
	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
		ChatId:    chat.ID.String(),
		ProcessId: "watched",
		Kind:      &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{}},
		At:        timestamppb.New(now.Add(2 * time.Second)),
	}}})
	require.NoError(t, err)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))
	resp, err = api.ReportChatProcessEvents(ctx, match(now.Add(3*time.Second), "ERR c"))
	require.NoError(t, err)
	require.Equal(t, []int32{0}, resp.GetClosedOutputEvents())
	require.Empty(t, poked)
}

// Postgres takes no NUL in text or jsonb. A report with NUL in its output
// or its process ID is written with U+FFFD in its place: a report that
// failed would be sent again forever and hold back every later event of
// the agent.
func TestReportChatProcessEventsNUL(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, _ := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	authzDB := dbauthz.New(db, rbac.NewAuthorizer(prometheus.NewRegistry()), logger, coderdtest.AccessControlStorePointer())
	mClock := quartz.NewMock(t)

	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	now := dbtime.Now()
	wakeup, err := fdb.InsertChatWakeup(ctx, forkdb.InsertChatWakeupParams{
		ID:        uuid.New(),
		ChatID:    chat.ID,
		CreatedBy: chat.OwnerID,
		Source:    "wait_for_events",
		Kind:      forkdb.ChatWakeupKindEvents,
		Prompt:    "continue",
		Timezone:  "UTC",
		Status:    forkdb.ChatWakeupStatusActive,
		NextRunAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		CreatedAt: now,
		UpdatedAt: now,
	})
	require.NoError(t, err)
	agentID := uuid.New()
	_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
		ID:        uuid.New(),
		WakeupID:  wakeup.ID,
		Kind:      forkdb.ChatWakeupWatchKindProcess,
		AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
		ProcessID: sql.NullString{String: "watched", Valid: true},
		Spec:      json.RawMessage(`{"output_pattern": "ERR", "output_max_events": 5}`),
		CreatedAt: now,
	})
	require.NoError(t, err)
	payload := func() forkdb.ChatProcessFired {
		t.Helper()
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
		require.NoError(t, err)
		require.Len(t, watches, 1)
		require.True(t, watches[0].FiredAt.Valid)
		var fired forkdb.ChatProcessFired
		require.NoError(t, json.Unmarshal(watches[0].FiredPayload.RawMessage, &fired))
		return fired
	}
	poked := make(chan uuid.UUID, 10)
	api := agentapi.New(agentapi.Options{
		AgentID:               agentID,
		AuthenticatedCtx:      ctx,
		Log:                   logger,
		Clock:                 mClock,
		Database:              authzDB,
		ForkChatProcessEvents: &agentapi.ForkChatProcessEvents{Poke: func(chatID uuid.UUID) { poked <- chatID }},
	}, database.Workspace{}, database.WorkspaceAgent{ID: agentID})

	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
		ChatId:    chat.ID.String(),
		ProcessId: "watched",
		Kind: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch_{OutputMatch: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch{
			Lines:    []string{"ERR a\x00b", "ERR \x00"},
			Matched:  2,
			WakeupId: wakeup.ID.String(),
		}},
		At: timestamppb.New(now),
	}}})
	require.NoError(t, err)
	require.Equal(t, "ERR a\uFFFDb\nERR \uFFFD", payload().Lines)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))

	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
		ChatId:    chat.ID.String(),
		ProcessId: "odd\x00id",
		Kind:      &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{OutputTail: "x\x00"}},
		At:        timestamppb.New(now),
	}, {
		ChatId:    chat.ID.String(),
		ProcessId: "watched",
		Kind: &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{
			ExitCode:   1,
			OutputTail: "a\x00b\x00\n",
		}},
		At: timestamppb.New(now.Add(time.Second)),
	}}})
	require.NoError(t, err)
	fired := payload()
	require.NotNil(t, fired.Exit)
	require.Equal(t, 1, fired.Exit.Code)
	require.Equal(t, "a\uFFFDb\uFFFD\n", fired.Exit.Tail)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))
}

// The output that an event carries is scrubbed of the chat's secret
// answers before it is stored, with one read of the answers per report
// and chat.
func TestReportChatProcessEventsScrub(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, _ := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	authzDB := dbauthz.New(db, rbac.NewAuthorizer(prometheus.NewRegistry()), logger, coderdtest.AccessControlStorePointer())
	mClock := quartz.NewMock(t)

	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	now := dbtime.Now()
	wakeup, err := fdb.InsertChatWakeup(ctx, forkdb.InsertChatWakeupParams{
		ID:        uuid.New(),
		ChatID:    chat.ID,
		CreatedBy: chat.OwnerID,
		Source:    "wait_for_events",
		Kind:      forkdb.ChatWakeupKindEvents,
		Prompt:    "continue",
		Timezone:  "UTC",
		Status:    forkdb.ChatWakeupStatusActive,
		NextRunAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		CreatedAt: now,
		UpdatedAt: now,
	})
	require.NoError(t, err)
	agentID := uuid.New()
	_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
		ID:        uuid.New(),
		WakeupID:  wakeup.ID,
		Kind:      forkdb.ChatWakeupWatchKindProcess,
		AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
		ProcessID: sql.NullString{String: "watched", Valid: true},
		Spec:      json.RawMessage(`{"output_pattern": "ERR", "output_max_events": 5}`),
		CreatedAt: now,
	})
	require.NoError(t, err)
	payload := func() forkdb.ChatProcessFired {
		t.Helper()
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
		require.NoError(t, err)
		require.Len(t, watches, 1)
		require.True(t, watches[0].FiredAt.Valid)
		var fired forkdb.ChatProcessFired
		require.NoError(t, json.Unmarshal(watches[0].FiredPayload.RawMessage, &fired))
		return fired
	}
	poked := make(chan uuid.UUID, 10)
	var reads []uuid.UUID
	api := agentapi.New(agentapi.Options{
		AgentID:          agentID,
		AuthenticatedCtx: ctx,
		Log:              logger,
		Clock:            mClock,
		Database:         authzDB,
		ForkChatProcessEvents: &agentapi.ForkChatProcessEvents{
			Poke: func(chatID uuid.UUID) { poked <- chatID },
			Scrub: func(_ context.Context, chatID uuid.UUID) (func(string) string, error) {
				reads = append(reads, chatID)
				return func(text string) string { return strings.ReplaceAll(text, "s3cr3t-value", "{{secret:call_s}}") }, nil
			},
		},
	}, database.Workspace{}, database.WorkspaceAgent{ID: agentID})

	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
		ChatId:    chat.ID.String(),
		ProcessId: "watched",
		Kind: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch_{OutputMatch: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch{
			Lines:    []string{"ERR s3cr3t-value", "ERR b"},
			Matched:  2,
			WakeupId: wakeup.ID.String(),
		}},
		At: timestamppb.New(now),
	}, {
		ChatId:    chat.ID.String(),
		ProcessId: "unwatched",
		Kind:      &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{OutputTail: "s3cr3t-value"}},
		At:        timestamppb.New(now),
	}}})
	require.NoError(t, err)
	require.Equal(t, "ERR {{secret:call_s}}\nERR b", payload().Lines)
	require.Equal(t, []uuid.UUID{chat.ID}, reads, "one read of the answers per report and chat")
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))

	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
		ChatId:    chat.ID.String(),
		ProcessId: "watched",
		Kind: &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{
			ExitCode:   1,
			OutputTail: "token s3cr3t-value\n",
		}},
		At: timestamppb.New(now.Add(2 * time.Second)),
	}}})
	require.NoError(t, err)
	fired := payload()
	require.NotNil(t, fired.Exit)
	require.Equal(t, "token {{secret:call_s}}\n", fired.Exit.Tail)
	require.Len(t, reads, 2)
}

// A failed read of the answers does not fail the report, which the agent
// would send again forever. The event is stored with its exit code and
// match count, and a fixed note stands in for its output.
func TestReportChatProcessEventsScrubReadFails(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, _ := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	authzDB := dbauthz.New(db, rbac.NewAuthorizer(prometheus.NewRegistry()), logger, coderdtest.AccessControlStorePointer())

	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	now := dbtime.Now()
	agentID := uuid.New()
	newWatch := func(processID string) uuid.UUID {
		t.Helper()
		wakeup, err := fdb.InsertChatWakeup(ctx, forkdb.InsertChatWakeupParams{
			ID:        uuid.New(),
			ChatID:    chat.ID,
			CreatedBy: chat.OwnerID,
			Source:    "wait_for_events",
			Kind:      forkdb.ChatWakeupKindEvents,
			Prompt:    "continue",
			Timezone:  "UTC",
			Status:    forkdb.ChatWakeupStatusActive,
			NextRunAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
			ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
			CreatedAt: now,
			UpdatedAt: now,
		})
		require.NoError(t, err)
		_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
			ID:        uuid.New(),
			WakeupID:  wakeup.ID,
			Kind:      forkdb.ChatWakeupWatchKindProcess,
			AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
			ProcessID: sql.NullString{String: processID, Valid: true},
			Spec:      json.RawMessage(`{"output_pattern": "ERR", "output_max_events": 5}`),
			CreatedAt: now,
		})
		require.NoError(t, err)
		return wakeup.ID
	}
	matchWakeup := newWatch("matched")
	exitWakeup := newWatch("exited")
	payload := func(wakeupID uuid.UUID) forkdb.ChatProcessFired {
		t.Helper()
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeupID)
		require.NoError(t, err)
		require.Len(t, watches, 1)
		require.True(t, watches[0].FiredAt.Valid)
		var fired forkdb.ChatProcessFired
		require.NoError(t, json.Unmarshal(watches[0].FiredPayload.RawMessage, &fired))
		return fired
	}
	poked := make(chan uuid.UUID, 10)
	reads := 0
	api := agentapi.New(agentapi.Options{
		AgentID:          agentID,
		AuthenticatedCtx: ctx,
		Log:              logger,
		Clock:            quartz.NewMock(t),
		Database:         authzDB,
		ForkChatProcessEvents: &agentapi.ForkChatProcessEvents{
			Poke: func(chatID uuid.UUID) { poked <- chatID },
			Scrub: func(context.Context, uuid.UUID) (func(string) string, error) {
				reads++
				return nil, xerrors.New("answers unavailable")
			},
		},
	}, database.Workspace{}, database.WorkspaceAgent{ID: agentID})

	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
		ChatId:    chat.ID.String(),
		ProcessId: "matched",
		Kind: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch_{OutputMatch: &agentproto.ReportChatProcessEventsRequest_Event_OutputMatch{
			Lines:    []string{"ERR s3cr3t-value"},
			Matched:  3,
			WakeupId: matchWakeup.String(),
		}},
		At: timestamppb.New(now),
	}, {
		ChatId:    chat.ID.String(),
		ProcessId: "exited",
		Kind: &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{
			ExitCode:   7,
			OutputTail: "token s3cr3t-value\n",
		}},
		At: timestamppb.New(now),
	}}})
	require.NoError(t, err)
	require.Equal(t, 1, reads, "one read per report and chat, also when it fails")

	matched := payload(matchWakeup)
	require.Equal(t, forkdb.ChatProcessOutputWithheld, matched.Lines)
	require.EqualValues(t, 3, matched.Matched)
	exited := payload(exitWakeup)
	require.NotNil(t, exited.Exit)
	require.Equal(t, 7, exited.Exit.Code)
	require.Equal(t, forkdb.ChatProcessOutputWithheld, exited.Exit.Tail)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))
}

// The scrub that coderd wires in reads the answers through the dbauthz
// store as the chat daemon. An event for a chat whose row is gone is acked
// and changes nothing.
func TestReportChatProcessEventsScrubProduction(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	authzDB := dbauthz.New(db, rbac.NewAuthorizer(prometheus.NewRegistry()), logger, coderdtest.AccessControlStorePointer())

	org := dbgen.Organization(t, db, database.Organization{})
	owner := dbgen.User(t, db, database.User{})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	newChat := func() database.Chat {
		return dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID})
	}
	chat := newChat()
	gone := newChat()
	const value = "s3cr3t-value-0123456789"
	require.NoError(t, fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{ChatID: chat.ID, ToolCallID: "ask", Value: value}))
	now := dbtime.Now()
	wakeup, err := fdb.InsertChatWakeup(ctx, forkdb.InsertChatWakeupParams{
		ID:        uuid.New(),
		ChatID:    chat.ID,
		CreatedBy: chat.OwnerID,
		Source:    "wait_for_events",
		Kind:      forkdb.ChatWakeupKindEvents,
		Prompt:    "continue",
		Timezone:  "UTC",
		Status:    forkdb.ChatWakeupStatusActive,
		NextRunAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		CreatedAt: now,
		UpdatedAt: now,
	})
	require.NoError(t, err)
	agentID := uuid.New()
	_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
		ID:        uuid.New(),
		WakeupID:  wakeup.ID,
		Kind:      forkdb.ChatWakeupWatchKindProcess,
		AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
		ProcessID: sql.NullString{String: "watched", Valid: true},
		Spec:      json.RawMessage(`{}`),
		CreatedAt: now,
	})
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "DELETE FROM chats WHERE id = $1", gone.ID)
	require.NoError(t, err)

	poked := make(chan uuid.UUID, 10)
	var readErrs []error
	scrubber := chatd.ForkSecretAnswerScrubber(authzDB)
	api := agentapi.New(agentapi.Options{
		AgentID:          agentID,
		AuthenticatedCtx: ctx,
		Log:              logger,
		Clock:            quartz.NewMock(t),
		Database:         authzDB,
		ForkChatProcessEvents: &agentapi.ForkChatProcessEvents{
			Poke: func(chatID uuid.UUID) { poked <- chatID },
			Scrub: func(ctx context.Context, chatID uuid.UUID) (func(string) string, error) {
				fn, err := scrubber(ctx, chatID)
				readErrs = append(readErrs, err)
				return fn, err
			},
		},
	}, database.Workspace{}, database.WorkspaceAgent{ID: agentID})

	_, err = api.ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
		ChatId:    gone.ID.String(),
		ProcessId: "watched",
		Kind:      &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{OutputTail: "gone " + value}},
		At:        timestamppb.New(now),
	}, {
		ChatId:    chat.ID.String(),
		ProcessId: "watched",
		Kind: &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{
			ExitCode:   2,
			OutputTail: "token " + value + "\n",
		}},
		At: timestamppb.New(now),
	}}})
	require.NoError(t, err)
	require.Len(t, readErrs, 2, "one read per chat of the report")
	for _, err := range readErrs {
		require.NoError(t, err, "the chat daemon reads the answers of any chat, also one whose row is gone")
	}

	watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
	require.NoError(t, err)
	require.Len(t, watches, 1)
	require.True(t, watches[0].FiredAt.Valid)
	var fired forkdb.ChatProcessFired
	require.NoError(t, json.Unmarshal(watches[0].FiredPayload.RawMessage, &fired))
	require.NotNil(t, fired.Exit)
	require.Equal(t, 2, fired.Exit.Code)
	require.Equal(t, "token {{secret:ask}}\n", fired.Exit.Tail)
	require.Equal(t, chat.ID, testutil.TryReceive(ctx, t, poked))
	select {
	case id := <-poked:
		t.Fatalf("unexpected poke of chat %s", id)
	default:
	}
}

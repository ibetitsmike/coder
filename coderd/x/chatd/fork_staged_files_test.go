package chatd_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestEffectiveStagedFilePolicy(t *testing.T) {
	t.Parallel()

	defaults := codersdk.ForkStagedFilePolicyValues{
		MaxFileBytes:         25 << 20,
		MaxChatBytes:         100 << 20,
		MaxChatFiles:         20,
		MaxOrganizationBytes: 500 << 20,
		RetentionSeconds:     86400,
		AllowedMediaTypes:    []string{},
		BlockedMediaTypes:    []string{},
	}
	require.Equal(t, defaults, chatd.EffectiveStagedFilePolicy(forkdb.ChatOrganizationStagedFilePolicy{}))

	got := chatd.EffectiveStagedFilePolicy(forkdb.ChatOrganizationStagedFilePolicy{
		MaxFileBytes:      sql.NullInt64{Int64: 1 << 40, Valid: true},
		MaxChatFiles:      sql.NullInt32{Int32: 3, Valid: true},
		RetentionSeconds:  sql.NullInt32{Int32: 3600, Valid: true},
		AllowedMediaTypes: []string{"text/*"},
	})
	want := defaults
	want.MaxFileBytes = chatd.StagedFileCeilingBytes
	want.MaxChatFiles = 3
	want.RetentionSeconds = 3600
	want.AllowedMediaTypes = []string{"text/*"}
	require.Equal(t, want, got, "a stored file limit never passes the ceiling")
}

func TestStagedMediaType(t *testing.T) {
	t.Parallel()

	normalized, err := chatd.NormalizeStagedMediaType("Text/Plain; charset=UTF-8")
	require.NoError(t, err)
	require.Equal(t, "text/plain", normalized)
	for _, invalid := range []string{"", "text", "text/plain; =x"} {
		_, err := chatd.NormalizeStagedMediaType(invalid)
		require.Error(t, err, invalid)
	}

	policy := func(allowed, blocked []string) codersdk.ForkStagedFilePolicyValues {
		return codersdk.ForkStagedFilePolicyValues{AllowedMediaTypes: allowed, BlockedMediaTypes: blocked}
	}
	for _, tc := range []struct {
		name      string
		policy    codersdk.ForkStagedFilePolicyValues
		mediaType string
		want      bool
	}{
		{"EmptyAllowsAll", policy(nil, nil), "application/zip", true},
		{"ExactAllowed", policy([]string{"application/pdf"}, nil), "application/pdf", true},
		{"NotAllowed", policy([]string{"application/pdf"}, nil), "application/zip", false},
		{"WildcardAllowed", policy([]string{"image/*"}, nil), "image/png", true},
		{"WildcardIsNotPrefix", policy([]string{"image/*"}, nil), "imagex/png", false},
		{"BlockedWins", policy([]string{"text/*"}, []string{"text/html"}), "text/html", false},
		{"BlockedWildcard", policy(nil, []string{"video/*"}), "video/mp4", false},
		{"BlockedOther", policy(nil, []string{"video/*"}), "text/plain", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, chatd.StagedMediaTypeAllowed(tc.policy, tc.mediaType))
		})
	}
}

func TestReserveStagedFile(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, _ := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	authzDB := dbauthz.New(db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()),
		slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}), coderdtest.AccessControlStorePointer())

	org := dbgen.Organization(t, db, database.Organization{})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: org.ID})
	newOwner := func() (database.User, database.Chat) {
		user := dbgen.User(t, db, database.User{})
		dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: user.ID, OrganizationID: org.ID})
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
		return user, chat
	}
	asUser := func(user database.User) context.Context {
		subject, _, err := httpmw.UserRBACSubject(dbauthz.AsSystemRestricted(ctx), db, user.ID, rbac.ScopeAll)
		require.NoError(t, err)
		return dbauthz.As(ctx, subject)
	}
	owner, chat := newOwner()
	otherOwner, otherChat := newOwner()
	ownerCtx := asUser(owner)
	otherCtx := asUser(otherOwner)

	// Each reservation runs as the chat owner against the dbauthz store, as
	// the upload endpoint will.
	reserve := func(userCtx context.Context, chat database.Chat, mediaType string, size int64) (forkdb.ChatStagedFile, error) {
		return chatd.ReserveStagedFile(userCtx, authzDB, chat.ID, "blob.bin", mediaType, size)
	}
	requireReason := func(t *testing.T, err error, reason string) {
		t.Helper()
		var policyErr *chatd.StagedFilePolicyError
		require.ErrorAs(t, err, &policyErr)
		require.Equal(t, reason, policyErr.Reason)
	}

	// Without a stored policy the defaults apply.
	file, err := reserve(ownerCtx, chat, "Application/Octet-Stream; x=y", 1024)
	require.NoError(t, err)
	require.Equal(t, "application/octet-stream", file.MediaType, "the stored media type is normalized")
	require.Equal(t, "uploading", file.State)
	require.WithinDuration(t, file.CreatedAt.Add(24*time.Hour), file.ExpiresAt, time.Minute, "the default retention is a day")
	_, err = reserve(ownerCtx, chat, "text/plain", 25<<20+1)
	requireReason(t, err, chatd.StagedFileReasonFileTooLarge)
	_, err = reserve(ownerCtx, chat, "not a type", 1)
	requireReason(t, err, chatd.StagedFileReasonMediaType)
	deleted, err := fdb.DeleteChatStagedFile(ctx, forkdb.DeleteChatStagedFileParams{ID: file.ID, ChatID: chat.ID})
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)

	_, err = fdb.UpsertChatOrganizationStagedFilePolicy(ctx, forkdb.UpsertChatOrganizationStagedFilePolicyParams{
		OrganizationID:       org.ID,
		MaxFileBytes:         sql.NullInt64{Int64: 100, Valid: true},
		MaxChatBytes:         sql.NullInt64{Int64: 150, Valid: true},
		MaxChatFiles:         sql.NullInt32{Int32: 2, Valid: true},
		MaxOrganizationBytes: sql.NullInt64{Int64: 250, Valid: true},
		RetentionSeconds:     sql.NullInt32{Int32: 3600, Valid: true},
		AllowedMediaTypes:    []string{"text/*"},
		BlockedMediaTypes:    []string{"text/html"},
	})
	require.NoError(t, err)

	_, err = reserve(ownerCtx, chat, "image/png", 10)
	requireReason(t, err, chatd.StagedFileReasonMediaType)
	_, err = reserve(ownerCtx, chat, "text/html", 10)
	requireReason(t, err, chatd.StagedFileReasonMediaType)
	_, err = reserve(ownerCtx, chat, "text/plain", 101)
	requireReason(t, err, chatd.StagedFileReasonFileTooLarge)

	// The first reservation is still uploading, and it counts.
	first, err := reserve(ownerCtx, chat, "text/plain", 100)
	require.NoError(t, err)
	require.Equal(t, "uploading", first.State)
	require.WithinDuration(t, first.CreatedAt.Add(time.Hour), first.ExpiresAt, time.Minute, "the retention comes from the policy")
	_, err = reserve(ownerCtx, chat, "text/plain", 51)
	requireReason(t, err, chatd.StagedFileReasonChatBytes)
	_, err = reserve(ownerCtx, chat, "text/plain", 50)
	require.NoError(t, err)
	_, err = reserve(ownerCtx, chat, "text/plain", 0)
	requireReason(t, err, chatd.StagedFileReasonChatFiles)

	// Another chat of the organization shares the organization total.
	_, err = reserve(otherCtx, otherChat, "text/plain", 100)
	require.NoError(t, err)
	_, err = reserve(otherCtx, otherChat, "text/plain", 1)
	requireReason(t, err, chatd.StagedFileReasonOrganizationBytes)

	// A user who cannot update the chat reserves nothing.
	_, err = reserve(otherCtx, chat, "text/plain", 0)
	require.Error(t, err)
	var policyErr *chatd.StagedFilePolicyError
	require.NotErrorAs(t, err, &policyErr)

	files, err := fdb.ListChatStagedFiles(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, files, 2, "a refused reservation writes nothing")
}

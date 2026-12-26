package coderd_test

// This file is fork code: it covers the uploads, the setting, the downloads
// and the message refusal of the fork-chat-stored-files experiment.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/audit"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

const forkStoredZip = "PK\x03\x04"

// forkStoredFilesStore blocks the insert of a large file until release is
// closed, and records the files whose bytes were read.
type forkStoredFilesStore struct {
	database.Store
	inserting chan struct{}
	release   chan struct{}
	read      chan uuid.UUID
}

func (s forkStoredFilesStore) ForkUnwrap() database.Store         { return s.Store }
func (forkStoredFilesStore) ForkWrap(s forkdb.Store) forkdb.Store { return s }

func (s forkStoredFilesStore) InsertChatFile(ctx context.Context, arg database.InsertChatFileParams) (database.InsertChatFileRow, error) {
	if len(arg.Data) > codersdk.MaxChatFileSizeBytes {
		s.inserting <- struct{}{}
		select {
		case <-s.release:
		case <-ctx.Done():
			return database.InsertChatFileRow{}, ctx.Err()
		}
	}
	return s.Store.InsertChatFile(ctx, arg)
}

func (s forkStoredFilesStore) GetChatFileByID(ctx context.Context, id uuid.UUID) (database.ChatFile, error) {
	s.read <- id
	return s.Store.GetChatFileByID(ctx, id)
}

func newForkStoredFilesClient(t *testing.T, opts *coderdtest.Options, experiments ...codersdk.Experiment) (*codersdk.ExperimentalClient, codersdk.CreateFirstUserResponse) {
	t.Helper()
	opts.DeploymentValues = coderdtest.DeploymentValues(t)
	for _, experiment := range experiments {
		opts.DeploymentValues.Experiments = append(opts.DeploymentValues.Experiments, string(experiment))
	}
	client := coderdtest.New(t, opts)
	return codersdk.NewExperimentalClient(client), coderdtest.CreateFirstUser(t, client)
}

func forkLargeText(size int) io.Reader {
	return strings.NewReader(strings.Repeat("a", size))
}

// forkEndlessBody returns a body that sends data and then nothing until ctx
// ends, so only a server that stops reading at its maximum answers. The server
// drains up to 256 KiB more before it answers.
func forkEndlessBody(ctx context.Context, data string) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, data)
		<-ctx.Done()
		_ = pw.CloseWithError(ctx.Err())
	}()
	return pr
}

func TestForkChatStoredFilesUpload(t *testing.T) {
	t.Parallel()
	const maxBytes = 1024
	db, ps := dbtestutil.NewDB(t)
	client, user := newForkStoredFilesClient(t, &coderdtest.Options{Database: db, Pubsub: ps},
		codersdk.ExperimentForkChatStoredFiles, codersdk.ExperimentForkHTMLAttachments)
	require.NoError(t, client.UpdateForkChatStoredFilesConfig(testutil.Context(t, testutil.WaitLong), codersdk.ForkChatStoredFilesConfig{MaxBytes: maxBytes}))
	zip := func(size int) string { return forkStoredZip + strings.Repeat("\x00", size-len(forkStoredZip)) }

	for _, tc := range []struct {
		name, contentType, file, body string
		// status is the refusal, and 0 for a stored file of type stored.
		status int
		stored string
	}{
		{name: "BelowMaximum", contentType: "application/zip", file: "a.zip", body: zip(maxBytes - 1), stored: "application/zip"},
		{name: "AtMaximum", contentType: "application/zip", file: "a.zip", body: zip(maxBytes), stored: "application/zip"},
		{name: "AboveMaximum", contentType: "application/zip", file: "a.zip", body: zip(maxBytes + 1), status: http.StatusRequestEntityTooLarge},
		{name: "UnknownTypeAboveMaximum", contentType: "application/octet-stream", file: "a.zip", body: zip(maxBytes + 1), status: http.StatusRequestEntityTooLarge},
		{name: "ReadableKeepsItsLimit", contentType: "text/plain", file: "a.txt", body: strings.Repeat("a", maxBytes+1), stored: "text/plain"},
		{name: "ReadableKeepsTypeCheck", contentType: "image/png", file: "a.png", body: zip(8), status: http.StatusBadRequest},
		{name: "ReadableBytesStayReadable", contentType: "application/yaml", file: "a.yaml", body: "a: b", stored: "text/plain"},
		{name: "ReadableBytesKeepTheirLimit", contentType: "application/yaml", file: "a.yaml", body: "a: " + strings.Repeat("b", maxBytes), stored: "text/plain"},
		{name: "NoName", contentType: "application/zip", body: zip(8), status: http.StatusBadRequest},
	} {
		// A reader that hides its length makes the client send no
		// Content-Length.
		for name, body := range map[string]io.Reader{
			"Length": strings.NewReader(tc.body), "NoLength": io.MultiReader(strings.NewReader(tc.body)),
		} {
			t.Run(tc.name+name, func(t *testing.T) {
				t.Parallel()
				ctx := testutil.Context(t, testutil.WaitLong)
				uploaded, err := client.UploadChatFile(ctx, user.OrganizationID, tc.contentType, tc.file, body)
				if tc.status != 0 {
					requireSDKError(t, err, tc.status)
					return
				}
				require.NoError(t, err)
				data, contentType, err := client.GetChatFile(ctx, uploaded.ID)
				require.NoError(t, err)
				require.Equal(t, tc.stored, contentType)
				require.Equal(t, tc.body, string(data))
			})
		}
	}

	t.Run("RefusesWhileReading", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		_, err := client.UploadChatFile(ctx, user.OrganizationID, "application/zip", "a.zip", forkEndlessBody(ctx, zip(codersdk.MaxChatFileSizeBytes+1<<20)))
		requireSDKError(t, err, http.StatusRequestEntityTooLarge)
	})

	t.Run("ContentLengthLongerThanBody", func(t *testing.T) {
		t.Parallel()
		conn, err := net.Dial("tcp", client.URL.Host)
		require.NoError(t, err)
		defer conn.Close()
		_, err = fmt.Fprintf(conn, "POST /api/v2/chats/files?organization=%s HTTP/1.1\r\nHost: %s\r\nCoder-Session-Token: %s\r\n"+
			"Content-Type: application/zip\r\nContent-Disposition: attachment; filename=lie.zip\r\nContent-Length: 1000\r\n\r\n%s",
			user.OrganizationID, client.URL.Host, client.SessionToken(), zip(10))
		require.NoError(t, err)
		require.NoError(t, conn.(*net.TCPConn).CloseWrite())
		response, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Contains(t, string(response), "HTTP/1.1 400")
		require.Contains(t, string(response), "Failed to read file from request.")
	})

	t.Run("ServedAsAttachment", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		const svg = `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
		large, err := db.InsertChatFile(dbauthz.AsSystemRestricted(ctx), database.InsertChatFileParams{
			OwnerID: user.UserID, OrganizationID: user.OrganizationID, Name: "large.html", Mimetype: "text/plain",
			Data: bytes.Repeat([]byte("a"), codersdk.MaxChatFileSizeBytes+1),
		})
		require.NoError(t, err)
		html, err := client.UploadChatFile(ctx, user.OrganizationID, "text/html", "page.html", strings.NewReader("<html><script>alert(1)</script></html>"))
		require.NoError(t, err)
		vector, err := client.UploadChatFile(ctx, user.OrganizationID, "image/svg+xml", "icon.svg", strings.NewReader(svg))
		require.NoError(t, err)
		member, _ := coderdtest.CreateAnotherUser(t, client.Client, user.OrganizationID)

		for id, contentType := range map[uuid.UUID]string{large.ID: "text/plain", html.ID: "text/html", vector.ID: "image/svg+xml"} {
			res, err := client.Request(ctx, http.MethodGet, fmt.Sprintf("/api/v2/chats/files/%s", id), nil)
			require.NoError(t, err)
			_ = res.Body.Close()
			require.Equal(t, http.StatusOK, res.StatusCode)
			require.Equal(t, contentType, res.Header.Get("Content-Type"))
			require.Equal(t, "nosniff", res.Header.Get("X-Content-Type-Options"))
			require.True(t, strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment;"), contentType)
			// The HTML viewer renders a page inline.
			require.Equal(t, http.StatusBadRequest, getForkHTMLAttachment(t, client.Client, id.String()).status)

			_, _, err = codersdk.NewExperimentalClient(member).GetChatFile(ctx, id)
			requireSDKError(t, err, http.StatusNotFound)
		}
		_, err = codersdk.NewExperimentalClient(member).UploadChatFile(ctx, uuid.New(), "application/zip", "a.zip", strings.NewReader(forkStoredZip))
		requireSDKError(t, err, http.StatusForbidden)
	})
}

func TestForkChatStoredFilesExperimentOff(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	client, user := newForkStoredFilesClient(t, &coderdtest.Options{})

	_, err := client.UploadChatFile(ctx, user.OrganizationID, "application/zip", "a.zip", strings.NewReader(forkStoredZip))
	require.Equal(t, "Unsupported file type.", requireSDKError(t, err, http.StatusBadRequest).Message)
	_, err = client.UploadChatFile(ctx, user.OrganizationID, "text/plain", "a.txt", forkLargeText(codersdk.MaxChatFileSizeBytes+1))
	require.Equal(t, "Maximum file size is 10485760 bytes.", requireSDKError(t, err, http.StatusRequestEntityTooLarge).Detail)
	_, err = client.ForkChatStoredFilesConfig(ctx)
	requireSDKError(t, err, http.StatusForbidden)
}

func TestForkChatStoredFilesConfig(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	auditor := audit.NewMock()
	db, ps := dbtestutil.NewDB(t)
	client, user := newForkStoredFilesClient(t, &coderdtest.Options{Database: db, Pubsub: ps, Auditor: auditor}, codersdk.ExperimentForkChatStoredFiles)
	member, _ := coderdtest.CreateAnotherUser(t, client.Client, user.OrganizationID)
	requireMax := func(want int64) {
		t.Helper()
		config, err := member.ForkChatStoredFilesConfig(ctx)
		require.NoError(t, err)
		require.Equal(t, want, config.MaxBytes)
	}
	requireMax(50 << 20)

	auditor.ResetLogs()
	require.NoError(t, client.UpdateForkChatStoredFilesConfig(ctx, codersdk.ForkChatStoredFilesConfig{MaxBytes: 100 << 20}))
	requireMax(100 << 20)
	require.Len(t, auditor.AuditLogs(), 1)
	require.Equal(t, database.ResourceTypeChatOperationalSettings, auditor.AuditLogs()[0].ResourceType)

	for _, invalid := range []int64{0, 100<<20 + 1} {
		requireSDKError(t, client.UpdateForkChatStoredFilesConfig(ctx, codersdk.ForkChatStoredFilesConfig{MaxBytes: invalid}), http.StatusBadRequest)
	}
	requireSDKError(t, member.UpdateForkChatStoredFilesConfig(ctx, codersdk.ForkChatStoredFilesConfig{MaxBytes: 1}), http.StatusForbidden)
	requireMax(100 << 20)

	// A value over the ceiling that is already in the database is capped.
	require.NoError(t, db.UpsertRuntimeConfig(dbauthz.AsSystemRestricted(ctx), database.UpsertRuntimeConfigParams{
		Key: "agents_chat_stored_file_max_bytes", Value: "209715200",
	}))
	requireMax(100 << 20)
}

func TestForkChatStoredFilesLarge(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	store := forkStoredFilesStore{Store: db, inserting: make(chan struct{}, 8), release: make(chan struct{}), read: make(chan uuid.UUID, 8)}
	client, user := newForkStoredFilesClient(t, &coderdtest.Options{Database: store, Pubsub: ps}, codersdk.ExperimentForkChatStoredFiles)
	upload := func() (codersdk.UploadChatFileResponse, error) {
		return client.UploadChatFile(ctx, user.OrganizationID, "text/plain", "large.txt", forkLargeText(codersdk.MaxChatFileSizeBytes+1))
	}

	// Two uploads wait in the insert, so they hold every slot.
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := upload()
			errs <- err
		}()
		testutil.RequireReceive(ctx, t, store.inserting)
	}
	_, err := upload()
	require.Contains(t, requireSDKError(t, err, http.StatusServiceUnavailable).Detail, "upload the file again")
	small, err := client.UploadChatFile(ctx, user.OrganizationID, "application/zip", "a.zip", strings.NewReader(forkStoredZip))
	require.NoError(t, err)
	close(store.release)
	for range 2 {
		require.NoError(t, testutil.RequireReceive(ctx, t, errs))
	}

	// Failed uploads free their slots too.
	require.NoError(t, client.UpdateForkChatStoredFilesConfig(ctx, codersdk.ForkChatStoredFilesConfig{MaxBytes: 11 << 20}))
	for range 2 {
		shortCtx := testutil.Context(t, testutil.WaitShort)
		_, err := client.UploadChatFile(shortCtx, user.OrganizationID, "text/plain", "large.txt", forkEndlessBody(shortCtx, strings.Repeat("a", 12<<20)))
		requireSDKError(t, err, http.StatusRequestEntityTooLarge)
	}
	large, err := upload()
	require.NoError(t, err)

	for id, detail := range map[uuid.UUID]string{small.ID: "file type that cannot be used", large.ID: "too large to be used"} {
		_, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
			OrganizationID: user.OrganizationID,
			Content:        []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeFile, FileID: id}},
		})
		require.Contains(t, requireSDKError(t, err, http.StatusBadRequest).Detail, detail)
	}
	require.Empty(t, store.read, "the refusal must not load the bytes")
}

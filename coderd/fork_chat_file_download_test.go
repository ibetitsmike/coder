package coderd_test

// This file is fork code: it covers the downloads of a chat file that the
// server reads in pieces.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkDownloadStore records which files are read whole, and calls onPiece
// before each piece query.
type forkDownloadStore struct {
	database.Store
	whole   chan uuid.UUID
	onPiece func(forkdb.GetChatFilePieceParams)
}

type forkDownloadQueries struct {
	forkdb.Store
	onPiece func(forkdb.GetChatFilePieceParams)
}

func (s forkDownloadStore) ForkUnwrap() database.Store { return s.Store }
func (s forkDownloadStore) ForkWrap(q forkdb.Store) forkdb.Store {
	return forkDownloadQueries{Store: q, onPiece: s.onPiece}
}

func (s forkDownloadStore) GetChatFileByID(ctx context.Context, id uuid.UUID) (database.ChatFile, error) {
	s.whole <- id
	return s.Store.GetChatFileByID(ctx, id)
}

func (q forkDownloadQueries) GetChatFilePiece(ctx context.Context, arg forkdb.GetChatFilePieceParams) ([]byte, error) {
	q.onPiece(arg)
	return q.Store.GetChatFilePiece(ctx, arg)
}

func TestForkChatFileDownload(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitSuperLong)
	db, ps, rawDB := dbtestutil.NewDBWithSQLDB(t)
	var doomed uuid.UUID
	store := forkDownloadStore{Store: db, whole: make(chan uuid.UUID, 16), onPiece: func(arg forkdb.GetChatFilePieceParams) {
		if arg.ID == doomed && arg.StartAt > 1 {
			_, err := rawDB.ExecContext(ctx, "DELETE FROM chat_files WHERE id = $1", arg.ID)
			require.NoError(t, err)
		}
	}}
	client, user := newForkStoredFilesClient(t, &coderdtest.Options{Database: store, Pubsub: ps}, codersdk.ExperimentForkHTMLAttachments)
	memberClient, _ := coderdtest.CreateAnotherUser(t, client.Client, user.OrganizationID)
	insert := func(name string, data []byte) uuid.UUID {
		row, err := db.InsertChatFile(dbauthz.AsSystemRestricted(ctx), database.InsertChatFileParams{
			OwnerID: user.UserID, OrganizationID: user.OrganizationID, Name: name, Mimetype: "text/plain", Data: data,
		})
		require.NoError(t, err)
		return row.ID
	}
	get := func(client *codersdk.Client, url string, header ...string) (forkHTMLAttachmentResponse, error) {
		res, err := client.Request(ctx, http.MethodGet, url, nil, func(r *http.Request) {
			if len(header) == 2 {
				r.Header.Set(header[0], header[1])
			}
		})
		require.NoError(t, err)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		return forkHTMLAttachmentResponse{status: res.StatusCode, header: res.Header, body: string(body)}, err
	}
	data := make([]byte, codersdk.MaxChatFileSizeBytes+1000)
	_, _ = rand.New(rand.NewSource(1)).Read(data) //nolint:gosec // Test data.
	sum := sha256.Sum256(data)
	large := insert("large.html", data)
	path := "/api/v2/chats/files/" + large.String()

	res, err := get(client.Client, path)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.status)
	require.Equal(t, strconv.Itoa(len(data)), res.header.Get("Content-Length"))
	require.Equal(t, sum, sha256.Sum256([]byte(res.body)))
	require.NotEmpty(t, res.header.Get("Last-Modified"))

	// The range crosses the end of the first piece.
	res, err = get(client.Client, path, "Range", "bytes=4194300-4194309")
	require.NoError(t, err)
	require.Equal(t, http.StatusPartialContent, res.status)
	require.Equal(t, string(data[4194300:4194310]), res.body)

	signed, err := client.ChatFileDownloadURL(ctx, large)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(sum[:]), signed.SHA256)
	require.EqualValues(t, len(data), signed.SizeBytes)
	res, err = get(codersdk.New(client.URL), signed.URL)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.status)
	require.Equal(t, sum, sha256.Sum256([]byte(res.body)))

	require.Equal(t, http.StatusBadRequest, getForkHTMLAttachment(t, client.Client, large.String()).status)
	res, err = get(memberClient, path)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, res.status)
	require.Empty(t, store.whole, "a large file must not be read whole")

	small := insert("small.txt", []byte("small"))
	res, err = get(client.Client, "/api/v2/chats/files/"+small.String())
	require.NoError(t, err)
	require.Equal(t, "small", res.body)
	require.Equal(t, small, testutil.RequireReceive(ctx, t, store.whole))

	// The client must not take the part it got for the file.
	for _, header := range [][]string{nil, {"Range", "bytes=0-9000000"}} {
		doomed = insert("doomed.txt", data)
		res, err = get(client.Client, "/api/v2/chats/files/"+doomed.String(), header...)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Less(t, len(res.body), 9000000)
	}
	doomed = insert("doomed.txt", data)
	_, err = client.ChatFileDownloadURL(ctx, doomed)
	requireSDKError(t, err, http.StatusInternalServerError)
}

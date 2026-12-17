package chatd

// This file is fork code: it holds the staged file policy of the
// fork-staged-attachments experiment and the reservation that charges an
// upload against it before the first byte arrives.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"slices"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// Built-in staged file limits. An organization can replace each one in
// chat_organization_staged_file_policies, and the file limit never passes
// StagedFileCeilingBytes, which the table also enforces.
const (
	StagedFileCeilingBytes            = 100 << 20
	defaultStagedFileBytes            = 25 << 20
	defaultStagedChatBytes            = 100 << 20
	defaultStagedChatFiles            = 20
	defaultStagedOrganizationBytes    = 500 << 20
	defaultStagedFileRetentionSeconds = 24 * 60 * 60
)

// Reasons of a StagedFilePolicyError.
const (
	StagedFileReasonFileTooLarge      = "file_too_large"
	StagedFileReasonMediaType         = "media_type"
	StagedFileReasonChatBytes         = "chat_bytes"
	StagedFileReasonChatFiles         = "chat_files"
	StagedFileReasonOrganizationBytes = "organization_bytes"
)

// StagedFilePolicyError is a reservation that the policy refuses.
type StagedFilePolicyError struct {
	// Reason is one of the StagedFileReason constants.
	Reason  string
	Message string
}

func (e *StagedFilePolicyError) Error() string { return e.Message }

// EffectiveStagedFilePolicy returns the default staged file limits, replaced
// by each limit that row sets.
func EffectiveStagedFilePolicy(row forkdb.ChatOrganizationStagedFilePolicy) codersdk.ForkStagedFilePolicyValues {
	p := codersdk.ForkStagedFilePolicyValues{
		MaxFileBytes:         defaultStagedFileBytes,
		MaxChatBytes:         defaultStagedChatBytes,
		MaxChatFiles:         defaultStagedChatFiles,
		MaxOrganizationBytes: defaultStagedOrganizationBytes,
		RetentionSeconds:     defaultStagedFileRetentionSeconds,
		AllowedMediaTypes:    append([]string{}, row.AllowedMediaTypes...),
		BlockedMediaTypes:    append([]string{}, row.BlockedMediaTypes...),
	}
	if row.MaxFileBytes.Valid {
		p.MaxFileBytes = min(row.MaxFileBytes.Int64, StagedFileCeilingBytes)
	}
	if row.MaxChatBytes.Valid {
		p.MaxChatBytes = row.MaxChatBytes.Int64
	}
	if row.MaxChatFiles.Valid {
		p.MaxChatFiles = int64(row.MaxChatFiles.Int32)
	}
	if row.MaxOrganizationBytes.Valid {
		p.MaxOrganizationBytes = row.MaxOrganizationBytes.Int64
	}
	if row.RetentionSeconds.Valid {
		p.RetentionSeconds = int64(row.RetentionSeconds.Int32)
	}
	return p
}

// NormalizeStagedMediaType returns the lowercase "type/subtype" of a media
// type without its parameters.
func NormalizeStagedMediaType(mediaType string) (string, error) {
	t, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		return "", xerrors.Errorf("parse media type %q: %w", mediaType, err)
	}
	if !strings.Contains(t, "/") {
		return "", xerrors.Errorf("media type %q has no subtype", mediaType)
	}
	return t, nil
}

// StagedMediaTypeAllowed reports whether the policy lets a normalized media
// type be staged. A blocked pattern wins, and an empty allowed list allows
// every type.
func StagedMediaTypeAllowed(p codersdk.ForkStagedFilePolicyValues, mediaType string) bool {
	matches := func(pattern string) bool {
		if prefix, ok := strings.CutSuffix(pattern, "/*"); ok {
			return strings.HasPrefix(mediaType, prefix+"/")
		}
		return pattern == mediaType
	}
	if slices.ContainsFunc(p.BlockedMediaTypes, matches) {
		return false
	}
	return len(p.AllowedMediaTypes) == 0 || slices.ContainsFunc(p.AllowedMediaTypes, matches)
}

// OrganizationStagedFilePolicy returns the staged file limits in force in the
// organization.
func OrganizationStagedFilePolicy(ctx context.Context, fdb forkdb.Store, organizationID uuid.UUID) (codersdk.ForkStagedFilePolicyValues, error) {
	//nolint:gocritic // Chat owners cannot read organization config, so chatd reads it.
	row, err := fdb.GetChatOrganizationStagedFilePolicy(dbauthz.AsChatd(ctx), organizationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return codersdk.ForkStagedFilePolicyValues{}, xerrors.Errorf("get staged file policy of organization %s: %w", organizationID, err)
	}
	return EffectiveStagedFilePolicy(row), nil
}

// ReserveStagedFile checks a new upload against the policy of the chat's
// organization and reserves its size. The reservation holds the quota lock of
// the organization, so concurrent reservations see each other, uploads in
// progress included. The chat access checks run with the caller's ctx.
func ReserveStagedFile(ctx context.Context, db database.Store, chatID uuid.UUID, name, mediaType string, sizeBytes int64) (forkdb.ChatStagedFile, error) {
	normalized, err := NormalizeStagedMediaType(mediaType)
	if err != nil {
		return forkdb.ChatStagedFile{}, &StagedFilePolicyError{Reason: StagedFileReasonMediaType, Message: "The attachment has no valid media type."}
	}
	if sizeBytes < 0 {
		return forkdb.ChatStagedFile{}, xerrors.Errorf("negative size %d", sizeBytes)
	}
	var file forkdb.ChatStagedFile
	err = forkdb.InTx(db, func(_ database.Store, ftx forkdb.Store) error {
		file, err = reserveStagedFileInTx(ctx, ftx, chatID, uuid.NullUUID{}, name, normalized, sizeBytes)
		return err
	}, nil)
	return file, err
}

// reserveStagedFileInTx runs the reservation of ReserveStagedFile in ftx, a
// transaction, for a normalized media type.
func reserveStagedFileInTx(ctx context.Context, ftx forkdb.Store, chatID uuid.UUID, uploadID uuid.NullUUID, name, mediaType string, sizeBytes int64) (forkdb.ChatStagedFile, error) {
	if err := ftx.AcquireChatStagedFileQuotaLock(ctx, chatID); err != nil {
		return forkdb.ChatStagedFile{}, xerrors.Errorf("lock staged file quota: %w", err)
	}
	usage, err := ftx.GetChatStagedFileUsage(ctx, chatID)
	if err != nil {
		return forkdb.ChatStagedFile{}, xerrors.Errorf("get staged file usage: %w", err)
	}
	p, err := OrganizationStagedFilePolicy(ctx, ftx, usage.OrganizationID)
	if err != nil {
		return forkdb.ChatStagedFile{}, err
	}
	if err := checkStagedFile(p, usage, mediaType, sizeBytes); err != nil {
		return forkdb.ChatStagedFile{}, err
	}
	file, err := ftx.InsertChatStagedFile(ctx, forkdb.InsertChatStagedFileParams{
		ID:               uuid.New(),
		ChatID:           chatID,
		Name:             name,
		MediaType:        mediaType,
		SizeBytes:        sizeBytes,
		UploadID:         uploadID,
		RetentionSeconds: int32(p.RetentionSeconds), //nolint:gosec // The table caps retention at 7 days.
	})
	if err != nil {
		return forkdb.ChatStagedFile{}, xerrors.Errorf("insert staged file: %w", err)
	}
	return file, nil
}

func checkStagedFile(p codersdk.ForkStagedFilePolicyValues, usage forkdb.GetChatStagedFileUsageRow, mediaType string, sizeBytes int64) error {
	switch {
	case !StagedMediaTypeAllowed(p, mediaType):
		return &StagedFilePolicyError{Reason: StagedFileReasonMediaType, Message: fmt.Sprintf("The organization does not allow staged attachments of type %s.", mediaType)}
	case sizeBytes > p.MaxFileBytes:
		return &StagedFilePolicyError{Reason: StagedFileReasonFileTooLarge, Message: fmt.Sprintf("The attachment is larger than the limit of %d bytes.", p.MaxFileBytes)}
	case usage.ChatFiles >= p.MaxChatFiles:
		return &StagedFilePolicyError{Reason: StagedFileReasonChatFiles, Message: fmt.Sprintf("The chat already holds %d staged attachments, the limit.", usage.ChatFiles)}
	case usage.ChatBytes+sizeBytes > p.MaxChatBytes:
		return &StagedFilePolicyError{Reason: StagedFileReasonChatBytes, Message: fmt.Sprintf("The chat would hold more than %d bytes of staged attachments.", p.MaxChatBytes)}
	case usage.OrganizationBytes+sizeBytes > p.MaxOrganizationBytes:
		return &StagedFilePolicyError{Reason: StagedFileReasonOrganizationBytes, Message: "The organization holds too many staged attachments. Try again after some are delivered or expire."}
	}
	return nil
}

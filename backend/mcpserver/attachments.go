package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/gabriel-vasile/mimetype"
)

// UploadPathPrefix is the HTTP route prefix for signed attachment PUT uploads.
const UploadPathPrefix = "/api/surmai/mcp/uploads"

const (
	maxInlineAttachmentBytes = 10 * 1024 * 1024  // 10 MB for inline base64
	maxSignedAttachmentBytes = 25 * 1024 * 1024  // 25 MB for signed HTTP PUT
	maxAttachmentsPerTrip    = 200               // per-trip count cap
	maxTripAttachmentBytes   = 250 * 1024 * 1024 // 250 MB total per trip

	uploadTicketTTL          = 5 * time.Minute
	completedTicketRetention = 15 * time.Minute
	maxPendingTicketsPerUser = 20

	uploadRateLimitCount  = 30
	uploadRateLimitWindow = 10 * time.Minute
)

var allowedAttachmentMIMEs = map[string]string{
	"application/pdf": ".pdf",
	"image/jpeg":      ".jpg",
	"image/png":       ".png",
	"image/webp":      ".webp",
	"text/plain":      ".txt",
	"text/markdown":   ".md",
}

var attachTargetCollections = map[string]string{
	"activity":       "activities",
	"lodging":        "lodgings",
	"transportation": "transportations",
	"expense":        "trip_expenses",
}

// AttachTarget names what an uploaded attachment should be linked to.
type AttachTarget struct {
	Type string `json:"type" jsonschema:"trip, activity, lodging, transportation or expense"`
	Id   string `json:"id,omitempty" jsonschema:"id of the activity, lodging, transportation or expense; required unless type is trip"`
}

// AttachmentRef is a booking or expense linked to an attachment.
type AttachmentRef struct {
	Type string `json:"type"`
	Id   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Attachment is one file attached to a trip.
type Attachment struct {
	Id          string          `json:"id"`
	Filename    string          `json:"filename"`
	ContentType string          `json:"contentType,omitempty"`
	SizeBytes   int64           `json:"sizeBytes,omitempty"`
	Note        string          `json:"note,omitempty"`
	AttachedTo  []AttachmentRef `json:"attachedTo,omitempty"`
}

// ---- uploadStore: pending signed PUT tickets and per-user rate limiting

type uploadTicketState int

const (
	ticketPending uploadTicketState = iota
	ticketUploading
	ticketCompleted
)

type uploadTicket struct {
	id           string
	secret       string
	userId       string
	tokenId      string
	tripId       string
	filename     string
	contentType  string
	note         string
	attachTo     *AttachTarget
	maxBytes     int64
	expiresAt    time.Time
	state        uploadTicketState
	completedAt  time.Time
	attachment   Attachment
	deduplicated bool
}

type uploadStore struct {
	mu      sync.Mutex
	tickets map[string]*uploadTicket
	uploads map[string][]time.Time // userId -> upload timestamps in window
	now     func() time.Time
}

func newUploadStore() *uploadStore {
	return &uploadStore{
		tickets: map[string]*uploadTicket{},
		uploads: map[string][]time.Time{},
		now:     time.Now,
	}
}

func (s *uploadStore) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *uploadStore) pruneLocked(now time.Time) {
	for id, ticket := range s.tickets {
		switch ticket.state {
		case ticketPending:
			if now.After(ticket.expiresAt) {
				delete(s.tickets, id)
			}
		case ticketCompleted:
			if now.Sub(ticket.completedAt) > completedTicketRetention {
				delete(s.tickets, id)
			}
		}
	}
}

func (s *uploadStore) checkRateLimit(userId string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkRateLimitLocked(userId, s.currentTime())
}

func (s *uploadStore) checkRateLimitLocked(userId string, now time.Time) error {
	cutoff := now.Add(-uploadRateLimitWindow)
	recent := s.uploads[userId]
	kept := recent[:0]
	for _, ts := range recent {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= uploadRateLimitCount {
		s.uploads[userId] = kept
		return fmt.Errorf("upload rate limit exceeded (at most %d uploads per %d minutes)", uploadRateLimitCount, int(uploadRateLimitWindow.Minutes()))
	}
	s.uploads[userId] = kept
	return nil
}

func (s *uploadStore) recordUpload(userId string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.currentTime()
	cutoff := now.Add(-uploadRateLimitWindow)
	recent := s.uploads[userId]
	kept := recent[:0]
	for _, ts := range recent {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.uploads[userId] = append(kept, now)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *uploadStore) createTicket(t *uploadTicket) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.currentTime()
	s.pruneLocked(now)

	if err := s.checkRateLimitLocked(t.userId, now); err != nil {
		return err
	}
	pendingCount := 0
	for _, existing := range s.tickets {
		if existing.userId == t.userId && existing.state == ticketPending {
			pendingCount++
		}
	}
	if pendingCount >= maxPendingTicketsPerUser {
		return errors.New("too many pending uploads; complete or wait for existing upload links to expire")
	}

	id, err := randomHex(16)
	if err != nil {
		return err
	}
	secret, err := randomHex(32)
	if err != nil {
		return err
	}
	t.id = id
	t.secret = secret
	t.expiresAt = now.Add(uploadTicketTTL)
	t.state = ticketPending
	s.tickets[id] = t
	return nil
}

// ---- list_attachments (read tool)

type ListAttachmentsOutput struct {
	TripId      string       `json:"tripId"`
	Attachments []Attachment `json:"attachments"`
}

func listAttachments(_ context.Context, c *caller, in TripInput) (ListAttachmentsOutput, error) {
	trip, err := c.trip(in.TripId)
	if err != nil {
		return ListAttachmentsOutput{}, err
	}
	records, err := c.tripContents("trip_attachments", trip, "created")
	if err != nil {
		return ListAttachmentsOutput{}, err
	}
	refs, err := c.attachmentRefs(trip)
	if err != nil {
		return ListAttachmentsOutput{}, err
	}

	fsys, fsErr := c.app.NewFilesystem()
	if fsErr == nil {
		defer fsys.Close()
	}

	out := ListAttachmentsOutput{
		TripId:      trip.Id,
		Attachments: make([]Attachment, 0, len(records)),
	}
	for _, r := range records {
		att := attachmentShape(r, fsys, refs[r.Id])
		out.Attachments = append(out.Attachments, att)
	}
	return out, nil
}

func (c *caller) attachmentRefs(trip *core.Record) (map[string][]AttachmentRef, error) {
	refs := map[string][]AttachmentRef{}
	contents, err := c.contents(trip)
	if err != nil {
		return nil, err
	}
	add := func(kind string, records []*core.Record, nameFn func(*core.Record) string) {
		for _, r := range records {
			for _, attId := range r.GetStringSlice("attachmentReferences") {
				refs[attId] = append(refs[attId], AttachmentRef{Type: kind, Id: r.Id, Name: nameFn(r)})
			}
		}
	}
	add("activity", contents.activities, func(r *core.Record) string { return r.GetString("name") })
	add("lodging", contents.lodgings, func(r *core.Record) string { return r.GetString("name") })
	add("transportation", contents.transportations, journeyTitle)
	add("expense", contents.expenses, func(r *core.Record) string { return r.GetString("name") })
	return refs, nil
}

func attachmentShape(r *core.Record, fsys *filesystem.System, refs []AttachmentRef) Attachment {
	att := Attachment{
		Id:         r.Id,
		Filename:   r.GetString("name"),
		Note:       r.GetString("note"),
		AttachedTo: refs,
	}
	if fileName := r.GetString("file"); fileName != "" && fsys != nil {
		if attrs, err := fsys.Attributes(r.BaseFilesPath() + "/" + fileName); err == nil && attrs != nil {
			att.SizeBytes = attrs.Size
			att.ContentType = baseMIME(attrs.ContentType)
		}
	}
	if att.ContentType == "" {
		att.ContentType = contentTypeFromFilename(r.GetString("file"))
	}
	return att
}

// ---- upload_attachment (Option A: inline base64 <= 10 MB)

type UploadAttachmentInput struct {
	TripId      string        `json:"tripId" jsonschema:"the trip id, from list_trips"`
	Filename    string        `json:"filename" jsonschema:"sanitized basename with no path separators, such as H0NGTUX.pdf"`
	ContentType string        `json:"contentType" jsonschema:"MIME type: application/pdf, image/jpeg, image/png, image/webp, text/plain or text/markdown"`
	DataBase64  string        `json:"dataBase64" jsonschema:"base64-encoded file bytes (at most 10 MB decoded)"`
	AttachTo    *AttachTarget `json:"attachTo,omitempty" jsonschema:"optional trip, activity, lodging, transportation or expense to link this attachment to"`
	Note        *string       `json:"note,omitempty" jsonschema:"optional short note about the attachment"`
}

type UploadAttachmentOutput struct {
	TripId       string     `json:"tripId"`
	Attachment   Attachment `json:"attachment"`
	Deduplicated bool       `json:"deduplicated,omitempty" jsonschema:"true when an identical file was already attached to the trip and reused"`
}

func (h *Handler) uploadAttachment(_ context.Context, c *caller, in UploadAttachmentInput) (UploadAttachmentOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return UploadAttachmentOutput{}, err
	}
	filename, err := sanitizeFilename(in.Filename)
	if err != nil {
		return UploadAttachmentOutput{}, err
	}
	contentType, ext, err := validateAllowedMIME(in.ContentType)
	if err != nil {
		return UploadAttachmentOutput{}, err
	}
	if err := h.uploads.checkRateLimit(c.user.Id); err != nil {
		return UploadAttachmentOutput{}, err
	}

	cleaned := stripBase64Whitespace(in.DataBase64)
	if cleaned == "" {
		return UploadAttachmentOutput{}, errors.New("dataBase64 is required")
	}
	if len(cleaned) > base64.StdEncoding.EncodedLen(maxInlineAttachmentBytes)+4 {
		return UploadAttachmentOutput{}, fmt.Errorf("file exceeds the %d MB limit for inline uploads; use create_attachment_upload for larger files", maxInlineAttachmentBytes/(1024*1024))
	}
	data, err := decodeBase64(cleaned)
	if err != nil {
		return UploadAttachmentOutput{}, errors.New("dataBase64 is not valid base64")
	}
	if len(data) == 0 {
		return UploadAttachmentOutput{}, errors.New("file cannot be empty")
	}
	if len(data) > maxInlineAttachmentBytes {
		return UploadAttachmentOutput{}, fmt.Errorf("file exceeds the %d MB limit for inline uploads; use create_attachment_upload for larger files", maxInlineAttachmentBytes/(1024*1024))
	}

	note := ""
	if in.Note != nil {
		note = strings.TrimSpace(*in.Note)
	}
	target, err := normalizeAttachTarget(trip.Id, in.AttachTo)
	if err != nil {
		return UploadAttachmentOutput{}, err
	}

	att, dedup, err := storeAttachment(c.app, trip.Id, filename, contentType, ext, note, data, target)
	if err != nil {
		return UploadAttachmentOutput{}, err
	}
	h.uploads.recordUpload(c.user.Id)
	return UploadAttachmentOutput{TripId: trip.Id, Attachment: att, Deduplicated: dedup}, nil
}

// ---- create_attachment_upload (Option B: signed HTTP PUT <= 25 MB)

type CreateAttachmentUploadInput struct {
	TripId      string        `json:"tripId" jsonschema:"the trip id, from list_trips"`
	Filename    string        `json:"filename" jsonschema:"sanitized basename with no path separators, such as boarding-pass.pdf"`
	ContentType string        `json:"contentType" jsonschema:"MIME type: application/pdf, image/jpeg, image/png, image/webp, text/plain or text/markdown"`
	SizeBytes   int64         `json:"sizeBytes,omitempty" jsonschema:"optional maximum or exact size in bytes (at most 25 MB)"`
	AttachTo    *AttachTarget `json:"attachTo,omitempty" jsonschema:"optional trip, activity, lodging, transportation or expense to link once uploaded"`
	Note        *string       `json:"note,omitempty" jsonschema:"optional short note about the attachment"`
}

type CreateAttachmentUploadOutput struct {
	TripId    string            `json:"tripId"`
	UploadId  string            `json:"uploadId"`
	UploadUrl string            `json:"uploadUrl"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	MaxBytes  int64             `json:"maxBytes"`
	ExpiresAt string            `json:"expiresAt"`
}

func (h *Handler) createAttachmentUpload(_ context.Context, c *caller, in CreateAttachmentUploadInput) (CreateAttachmentUploadOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return CreateAttachmentUploadOutput{}, err
	}
	filename, err := sanitizeFilename(in.Filename)
	if err != nil {
		return CreateAttachmentUploadOutput{}, err
	}
	contentType, _, err := validateAllowedMIME(in.ContentType)
	if err != nil {
		return CreateAttachmentUploadOutput{}, err
	}
	maxBytes := int64(maxSignedAttachmentBytes)
	if in.SizeBytes < 0 {
		return CreateAttachmentUploadOutput{}, errors.New("sizeBytes must be a positive number")
	}
	if in.SizeBytes > maxSignedAttachmentBytes {
		return CreateAttachmentUploadOutput{}, fmt.Errorf("file exceeds the %d MB upload limit", maxSignedAttachmentBytes/(1024*1024))
	}
	if in.SizeBytes > 0 {
		maxBytes = in.SizeBytes
	}

	target, err := normalizeAttachTarget(trip.Id, in.AttachTo)
	if err != nil {
		return CreateAttachmentUploadOutput{}, err
	}
	if target != nil && target.Type != "trip" {
		if _, err := findAttachTarget(c.app, trip.Id, target); err != nil {
			return CreateAttachmentUploadOutput{}, err
		}
	}
	if err := checkTripAttachmentQuota(c.app, trip.Id, maxBytes); err != nil {
		return CreateAttachmentUploadOutput{}, err
	}

	note := ""
	if in.Note != nil {
		note = strings.TrimSpace(*in.Note)
	}
	if len(note) > 1000 {
		return CreateAttachmentUploadOutput{}, errors.New("note must be at most 1000 characters")
	}

	ticket := &uploadTicket{
		userId:      c.user.Id,
		tokenId:     c.tokenId,
		tripId:      trip.Id,
		filename:    filename,
		contentType: contentType,
		note:        note,
		attachTo:    target,
		maxBytes:    maxBytes,
	}
	if err := h.uploads.createTicket(ticket); err != nil {
		return CreateAttachmentUploadOutput{}, err
	}

	uploadPath := UploadPathPrefix + "/" + ticket.id
	uploadURL := uploadPath
	if c.baseURL != "" {
		uploadURL = c.baseURL + uploadPath
	}

	return CreateAttachmentUploadOutput{
		TripId:    trip.Id,
		UploadId:  ticket.id,
		UploadUrl: uploadURL,
		Method:    http.MethodPut,
		Headers: map[string]string{
			"Content-Type":   contentType,
			"X-Upload-Token": ticket.secret,
		},
		MaxBytes:  maxBytes,
		ExpiresAt: ticket.expiresAt.UTC().Format(time.RFC3339),
	}, nil
}

// ---- confirm_attachment_upload

type ConfirmAttachmentUploadInput struct {
	TripId   string        `json:"tripId" jsonschema:"the trip id, from list_trips"`
	UploadId string        `json:"uploadId" jsonschema:"the uploadId returned by create_attachment_upload"`
	AttachTo *AttachTarget `json:"attachTo,omitempty" jsonschema:"optional trip, activity, lodging, transportation or expense to link the uploaded file to"`
}

func (h *Handler) confirmAttachmentUpload(_ context.Context, c *caller, in ConfirmAttachmentUploadInput) (UploadAttachmentOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return UploadAttachmentOutput{}, err
	}
	target, err := normalizeAttachTarget(trip.Id, in.AttachTo)
	if err != nil {
		return UploadAttachmentOutput{}, err
	}

	id := strings.TrimSpace(in.UploadId)
	h.uploads.mu.Lock()
	h.uploads.pruneLocked(h.uploads.currentTime())
	ticket, ok := h.uploads.tickets[id]
	var state uploadTicketState
	var att Attachment
	var dedup bool
	if ok {
		if ticket.userId != c.user.Id || ticket.tripId != trip.Id {
			ok = false
		} else {
			state = ticket.state
			att = ticket.attachment
			dedup = ticket.deduplicated
		}
	}
	h.uploads.mu.Unlock()

	if !ok {
		return UploadAttachmentOutput{}, errors.New("upload not found or expired")
	}
	if state != ticketCompleted {
		return UploadAttachmentOutput{}, errors.New("upload has not been completed yet; send the file with HTTP PUT to uploadUrl first")
	}

	if target != nil && target.Type != "trip" {
		ref, err := linkAttachmentToTarget(c.app, trip.Id, att.Id, target)
		if err != nil {
			return UploadAttachmentOutput{}, err
		}
		if ref != nil && !slices.ContainsFunc(att.AttachedTo, func(r AttachmentRef) bool {
			return r.Type == ref.Type && r.Id == ref.Id
		}) {
			att.AttachedTo = append(att.AttachedTo, *ref)
		}
	}

	return UploadAttachmentOutput{TripId: trip.Id, Attachment: att, Deduplicated: dedup}, nil
}

// ServeUpload handles signed HTTP PUT uploads created by create_attachment_upload.
func (h *Handler) ServeUpload(e *core.RequestEvent) error {
	settings := FetchSettings(e.App)
	if !settings.Enabled {
		return e.NotFoundError("The MCP server is turned off on this site.", nil)
	}
	if !settings.WriteToolsEnabled {
		return e.ForbiddenError("MCP write tools are turned off on this site.", nil)
	}

	uploadId := strings.TrimSpace(e.Request.PathValue("uploadId"))
	tokenHeader := e.Request.Header.Get("X-Upload-Token")
	if uploadId == "" || tokenHeader == "" {
		return e.UnauthorizedError("Missing upload token.", nil)
	}

	h.uploads.mu.Lock()
	now := h.uploads.currentTime()
	h.uploads.pruneLocked(now)
	ticket, ok := h.uploads.tickets[uploadId]
	if !ok {
		h.uploads.mu.Unlock()
		return e.NotFoundError("Upload link not found or expired.", nil)
	}
	if subtle.ConstantTimeCompare([]byte(tokenHeader), []byte(ticket.secret)) != 1 {
		h.uploads.mu.Unlock()
		return e.UnauthorizedError("Invalid upload token.", nil)
	}
	if ticket.state != ticketPending {
		h.uploads.mu.Unlock()
		return e.Error(http.StatusConflict, "Upload link has already been used.", nil)
	}
	if now.After(ticket.expiresAt) {
		delete(h.uploads.tickets, uploadId)
		h.uploads.mu.Unlock()
		return e.Error(http.StatusGone, "Upload link has expired.", nil)
	}
	// Atomically claim the single-use ticket.
	ticket.state = ticketUploading
	ticketCopy := *ticket
	h.uploads.mu.Unlock()

	failTicket := func() {
		h.uploads.mu.Lock()
		delete(h.uploads.tickets, uploadId)
		h.uploads.mu.Unlock()
	}

	// Re-verify the user, token (if still active), and trip write access.
	user, err := e.App.FindRecordById("users", ticketCopy.userId)
	if err != nil {
		failTicket()
		return e.UnauthorizedError("User not found.", nil)
	}
	if ticketCopy.tokenId != "" {
		tokRecord, err := e.App.FindRecordById(TokensCollection, ticketCopy.tokenId)
		if err != nil || tokRecord.GetString("user") != user.Id || tokRecord.GetString("scope") != ScopeReadWrite {
			failTicket()
			return e.UnauthorizedError("MCP token is no longer valid.", nil)
		}
		if exp := settings.expiry(tokRecord); !exp.IsZero() && now.After(exp) {
			failTicket()
			return e.UnauthorizedError("MCP token has expired.", nil)
		}
	}
	c := &caller{app: e.App, user: user}
	if _, err := c.writableTrip(ticketCopy.tripId); err != nil {
		failTicket()
		return e.ForbiddenError("You no longer have permission to edit this trip.", nil)
	}

	if reqCT := baseMIME(e.Request.Header.Get("Content-Type")); reqCT != "" && reqCT != "application/octet-stream" && reqCT != ticketCopy.contentType {
		failTicket()
		return e.BadRequestError(fmt.Sprintf("Content-Type %q does not match expected %q.", reqCT, ticketCopy.contentType), nil)
	}

	data, err := io.ReadAll(io.LimitReader(e.Request.Body, ticketCopy.maxBytes+1))
	if err != nil {
		failTicket()
		return e.BadRequestError("Could not read upload body.", err)
	}
	if len(data) == 0 {
		failTicket()
		return e.BadRequestError("Upload body cannot be empty.", nil)
	}
	if int64(len(data)) > ticketCopy.maxBytes {
		failTicket()
		return e.Error(http.StatusRequestEntityTooLarge, fmt.Sprintf("File exceeds the maximum allowed size of %d bytes.", ticketCopy.maxBytes), nil)
	}

	ext := allowedAttachmentMIMEs[ticketCopy.contentType]
	att, dedup, err := storeAttachment(e.App, ticketCopy.tripId, ticketCopy.filename, ticketCopy.contentType, ext, ticketCopy.note, data, ticketCopy.attachTo)
	if err != nil {
		failTicket()
		return e.BadRequestError(err.Error(), nil)
	}
	h.uploads.recordUpload(user.Id)

	h.uploads.mu.Lock()
	if live, exists := h.uploads.tickets[uploadId]; exists {
		live.state = ticketCompleted
		live.completedAt = h.uploads.currentTime()
		live.attachment = att
		live.deduplicated = dedup
	}
	h.uploads.mu.Unlock()

	e.App.Logger().Info("MCP attachment uploaded via PUT", "trip", ticketCopy.tripId, "user", user.Id, "attachment", att.Id, "size", att.SizeBytes)
	return e.JSON(http.StatusOK, UploadAttachmentOutput{
		TripId:       ticketCopy.tripId,
		Attachment:   att,
		Deduplicated: dedup,
	})
}

// ---- delete_attachment

type DeleteAttachmentInput struct {
	TripId       string `json:"tripId" jsonschema:"the trip id, from list_trips"`
	AttachmentId string `json:"attachmentId" jsonschema:"the id of the attachment to delete, from list_attachments"`
}

type DeleteAttachmentOutput struct {
	TripId    string `json:"tripId"`
	DeletedId string `json:"deletedId"`
}

var errAttachmentNotFound = errors.New("attachment not found on this trip")

func deleteAttachment(_ context.Context, c *caller, in DeleteAttachmentInput) (DeleteAttachmentOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return DeleteAttachmentOutput{}, err
	}
	id := strings.TrimSpace(in.AttachmentId)
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("trip_attachments", id)
		if err != nil || record.GetString("trip") != trip.Id {
			return errAttachmentNotFound
		}
		if err := txApp.Delete(record); err != nil {
			return fmt.Errorf("could not delete the attachment: %w", err)
		}
		return nil
	})
	if err != nil {
		return DeleteAttachmentOutput{}, err
	}
	return DeleteAttachmentOutput{TripId: trip.Id, DeletedId: id}, nil
}

// ---- shared attachment validation, deduplication and storage

func sanitizeFilename(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("filename is required")
	}
	if utf8.RuneCountInString(name) > 255 {
		return "", errors.New("filename must be at most 255 characters")
	}
	if strings.ContainsAny(name, `/\`) {
		return "", errors.New("filename must be a basename without path separators")
	}
	if strings.Contains(name, "..") {
		return "", errors.New("filename must not contain '..'")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("filename must not contain control characters")
		}
	}
	if name == "." {
		return "", errors.New("filename is not valid")
	}
	return name, nil
}

func baseMIME(ct string) string {
	ct = strings.TrimSpace(strings.ToLower(ct))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	return ct
}

func validateAllowedMIME(raw string) (string, string, error) {
	ct := baseMIME(raw)
	ext, ok := allowedAttachmentMIMEs[ct]
	if !ok {
		allowed := make([]string, 0, len(allowedAttachmentMIMEs))
		for k := range allowedAttachmentMIMEs {
			allowed = append(allowed, k)
		}
		slices.Sort(allowed)
		return "", "", fmt.Errorf("contentType %q is not allowed; must be one of %s", raw, strings.Join(allowed, ", "))
	}
	return ct, ext, nil
}

func verifyMagicBytes(contentType string, data []byte) error {
	detected := baseMIME(mimetype.Detect(data).String())
	switch contentType {
	case "application/pdf":
		if !bytes.HasPrefix(data, []byte("%PDF-")) || detected != "application/pdf" {
			return fmt.Errorf("file contents do not match %s (detected %s)", contentType, detected)
		}
	case "image/jpeg":
		if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF || detected != "image/jpeg" {
			return fmt.Errorf("file contents do not match %s (detected %s)", contentType, detected)
		}
	case "image/png":
		if !bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}) || detected != "image/png" {
			return fmt.Errorf("file contents do not match %s (detected %s)", contentType, detected)
		}
	case "image/webp":
		if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" || detected != "image/webp" {
			return fmt.Errorf("file contents do not match %s (detected %s)", contentType, detected)
		}
	case "text/plain", "text/markdown":
		if detected != "text/plain" || !utf8.Valid(data) || bytes.Contains(data, []byte{0}) {
			return fmt.Errorf("file contents do not match %s (detected %s)", contentType, detected)
		}
		trimmed := strings.ToLower(strings.TrimSpace(string(data[:min(len(data), 512)])))
		for _, bad := range []string{"<!doctype html", "<html", "<script", "<svg"} {
			if strings.HasPrefix(trimmed, bad) {
				return fmt.Errorf("HTML/SVG content is not allowed as %s", contentType)
			}
		}
	default:
		return fmt.Errorf("unsupported contentType %q", contentType)
	}
	return nil
}

func stripBase64Whitespace(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
}

func decodeBase64(s string) ([]byte, error) {
	if data, err := base64.StdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func normalizeAttachTarget(tripId string, target *AttachTarget) (*AttachTarget, error) {
	if target == nil {
		return nil, nil
	}
	kind := strings.ToLower(strings.TrimSpace(target.Type))
	id := strings.TrimSpace(target.Id)
	if kind == "" || kind == "trip" {
		if id != "" && id != tripId {
			return nil, errors.New("attachTo.id must match tripId when attachTo.type is trip")
		}
		return &AttachTarget{Type: "trip", Id: tripId}, nil
	}
	if _, ok := attachTargetCollections[kind]; !ok {
		return nil, fmt.Errorf("attachTo.type must be one of trip, activity, lodging, transportation or expense, not %q", target.Type)
	}
	if id == "" {
		return nil, fmt.Errorf("attachTo.id is required when attachTo.type is %s", kind)
	}
	return &AttachTarget{Type: kind, Id: id}, nil
}

func findAttachTarget(app core.App, tripId string, target *AttachTarget) (*core.Record, error) {
	collection, ok := attachTargetCollections[target.Type]
	if !ok {
		return nil, fmt.Errorf("unknown attachTo.type %q", target.Type)
	}
	record, err := app.FindRecordById(collection, target.Id)
	if err != nil || record.GetString("trip") != tripId {
		return nil, fmt.Errorf("%s %q not found on this trip", target.Type, target.Id)
	}
	return record, nil
}

func linkAttachmentToTarget(app core.App, tripId, attachmentId string, target *AttachTarget) (*AttachmentRef, error) {
	if target == nil || target.Type == "trip" {
		return nil, nil
	}
	var ref *AttachmentRef
	err := app.RunInTransaction(func(txApp core.App) error {
		rec, err := findAttachTarget(txApp, tripId, target)
		if err != nil {
			return err
		}
		refs := rec.GetStringSlice("attachmentReferences")
		if !slices.Contains(refs, attachmentId) {
			refs = append(refs, attachmentId)
			rec.Set("attachmentReferences", refs)
			if err := txApp.Save(rec); err != nil {
				return fmt.Errorf("could not attach file to %s: %w", target.Type, err)
			}
		}
		name := rec.GetString("name")
		if target.Type == "transportation" {
			name = journeyTitle(rec)
		}
		ref = &AttachmentRef{Type: target.Type, Id: rec.Id, Name: name}
		return nil
	})
	return ref, err
}

func checkTripAttachmentQuota(app core.App, tripId string, incomingBytes int64) error {
	existing, err := app.FindAllRecords("trip_attachments", dbx.HashExp{"trip": tripId})
	if err != nil {
		return err
	}
	if len(existing) >= maxAttachmentsPerTrip {
		return fmt.Errorf("trip has reached the limit of %d attachments", maxAttachmentsPerTrip)
	}
	fsys, err := app.NewFilesystem()
	if err != nil {
		return nil
	}
	defer fsys.Close()

	var total int64
	for _, r := range existing {
		if fn := r.GetString("file"); fn != "" {
			if attrs, err := fsys.Attributes(r.BaseFilesPath() + "/" + fn); err == nil && attrs != nil {
				total += attrs.Size
			}
		}
	}
	if total+incomingBytes > maxTripAttachmentBytes {
		return fmt.Errorf("trip attachments would exceed the %d MB total quota", maxTripAttachmentBytes/(1024*1024))
	}
	return nil
}

// findDuplicateAttachment returns an existing attachment on tripId with the
// exact same SHA-256 hash as data, checking file size first to avoid reading
// unrelated files.
func findDuplicateAttachment(app core.App, tripId string, data []byte) (*core.Record, error) {
	existing, err := app.FindAllRecords("trip_attachments", dbx.HashExp{"trip": tripId})
	if err != nil || len(existing) == 0 {
		return nil, err
	}
	fsys, err := app.NewFilesystem()
	if err != nil {
		return nil, nil
	}
	defer fsys.Close()

	wantSize := int64(len(data))
	wantHash := sha256.Sum256(data)

	for _, r := range existing {
		fn := r.GetString("file")
		if fn == "" {
			continue
		}
		key := r.BaseFilesPath() + "/" + fn
		attrs, err := fsys.Attributes(key)
		if err != nil || attrs == nil || attrs.Size != wantSize {
			continue
		}
		reader, err := fsys.GetReader(key)
		if err != nil {
			continue
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, reader)
		_ = reader.Close()
		if copyErr != nil {
			continue
		}
		if bytes.Equal(h.Sum(nil), wantHash[:]) {
			return r, nil
		}
	}
	return nil, nil
}

func storeAttachment(
	app core.App,
	tripId, filename, contentType, ext, note string,
	data []byte,
	target *AttachTarget,
) (Attachment, bool, error) {
	if err := verifyMagicBytes(contentType, data); err != nil {
		return Attachment{}, false, err
	}
	if len(note) > 1000 {
		return Attachment{}, false, errors.New("note must be at most 1000 characters")
	}

	// Verify target belongs to trip before doing any writes.
	if target != nil && target.Type != "trip" {
		if _, err := findAttachTarget(app, tripId, target); err != nil {
			return Attachment{}, false, err
		}
	}

	// Check SHA-256 deduplication first.
	if dup, err := findDuplicateAttachment(app, tripId, data); err == nil && dup != nil {
		var attached []AttachmentRef
		if target != nil && target.Type != "trip" {
			ref, err := linkAttachmentToTarget(app, tripId, dup.Id, target)
			if err != nil {
				return Attachment{}, false, err
			}
			if ref != nil {
				attached = append(attached, *ref)
			}
		} else {
			attached = []AttachmentRef{{Type: "trip", Id: tripId}}
		}
		return Attachment{
			Id:          dup.Id,
			Filename:    dup.GetString("name"),
			ContentType: contentType,
			SizeBytes:   int64(len(data)),
			Note:        dup.GetString("note"),
			AttachedTo:  attached,
		}, true, nil
	}

	if err := checkTripAttachmentQuota(app, tripId, int64(len(data))); err != nil {
		return Attachment{}, false, err
	}

	storageID, err := randomHex(16)
	if err != nil {
		return Attachment{}, false, err
	}
	fsFile, err := filesystem.NewFileFromBytes(data, storageID+ext)
	if err != nil {
		return Attachment{}, false, fmt.Errorf("could not prepare file: %w", err)
	}

	var saved Attachment
	err = app.RunInTransaction(func(txApp core.App) error {
		collection, err := txApp.FindCollectionByNameOrId("trip_attachments")
		if err != nil {
			return err
		}
		record := core.NewRecord(collection)
		record.Set("trip", tripId)
		record.Set("name", filename)
		record.Set("file", fsFile)
		if note != "" {
			record.Set("note", note)
		}
		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save attachment: %w", err)
		}

		attached := []AttachmentRef{}
		if target != nil && target.Type != "trip" {
			rec, err := findAttachTarget(txApp, tripId, target)
			if err != nil {
				return err
			}
			refs := rec.GetStringSlice("attachmentReferences")
			if !slices.Contains(refs, record.Id) {
				refs = append(refs, record.Id)
				rec.Set("attachmentReferences", refs)
				if err := txApp.Save(rec); err != nil {
					return fmt.Errorf("could not attach file to %s: %w", target.Type, err)
				}
			}
			name := rec.GetString("name")
			if target.Type == "transportation" {
				name = journeyTitle(rec)
			}
			attached = append(attached, AttachmentRef{Type: target.Type, Id: rec.Id, Name: name})
		} else {
			attached = append(attached, AttachmentRef{Type: "trip", Id: tripId})
		}

		saved = Attachment{
			Id:          record.Id,
			Filename:    record.GetString("name"),
			ContentType: contentType,
			SizeBytes:   int64(len(data)),
			Note:        record.GetString("note"),
			AttachedTo:  attached,
		}
		return nil
	})
	if err != nil {
		return Attachment{}, false, err
	}
	return saved, false, nil
}

func contentTypeFromFilename(name string) string {
	lower := strings.ToLower(name)
	for mime, ext := range allowedAttachmentMIMEs {
		if strings.HasSuffix(lower, ext) {
			return mime
		}
	}
	if strings.HasSuffix(lower, ".jpeg") {
		return "image/jpeg"
	}
	if strings.HasSuffix(lower, ".gif") {
		return "image/gif"
	}
	return ""
}

package mcpserver_test

import (
	"backend/mcpserver"
	"backend/testutil"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var (
	samplePDF  = []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n")
	samplePDF2 = []byte("%PDF-1.4\n1 0 obj<< /Title (Boarding Pass) >>endobj\ntrailer<<>>\n%%EOF\n")
	// Minimal valid 1x1 PNG
	samplePNG = []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
		0x00, 0x00, 0x00, 0x0c, 'I', 'D', 'A', 'T',
		0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00, 0x00, 0x03, 0x01, 0x01, 0x00,
		0x18, 0xdd, 0x8d, 0xb0,
		0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
	}
	sampleMD = []byte("# Packing checklist\n\n- Passport\n- Sunglasses\n")
)

func TestUploadListAndDeleteAttachmentInline(t *testing.T) {
	s := newWritingServer(t)

	// Upload a PDF attached to the seeded transportation.
	var up mcpserver.UploadAttachmentOutput
	s.ok(tokens["collaborator"], "upload_attachment", map[string]any{
		"tripId":      tripId,
		"filename":    "H0NGTUX.pdf",
		"contentType": "application/pdf",
		"dataBase64":  base64.StdEncoding.EncodeToString(samplePDF),
		"attachTo":    map[string]any{"type": "transportation", "id": transportId},
		"note":        "Transavia e-ticket",
	}, &up)
	if up.Attachment.Id == "" || up.Attachment.Filename != "H0NGTUX.pdf" ||
		up.Attachment.ContentType != "application/pdf" || up.Attachment.SizeBytes != int64(len(samplePDF)) ||
		up.Attachment.Note != "Transavia e-ticket" || up.Deduplicated ||
		len(up.Attachment.AttachedTo) != 1 || up.Attachment.AttachedTo[0].Type != "transportation" || up.Attachment.AttachedTo[0].Id != transportId {
		t.Fatalf("unexpected upload result: %s", pretty(up))
	}

	// Stored filename on disk must be randomized (not the user-supplied basename).
	attRec, err := s.app.FindRecordById("trip_attachments", up.Attachment.Id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(attRec.GetString("file"), "H0NGTUX") {
		t.Fatalf("stored filename should be randomized, got %q", attRec.GetString("file"))
	}

	// Re-uploading the exact same bytes deduplicates and links to a second target (activity).
	var dedup mcpserver.UploadAttachmentOutput
	s.ok(tokens["owner"], "upload_attachment", map[string]any{
		"tripId":      tripId,
		"filename":    "copy.pdf",
		"contentType": "application/pdf",
		"dataBase64":  base64.StdEncoding.EncodeToString(samplePDF),
		"attachTo":    map[string]any{"type": "activity", "id": activityId},
	}, &dedup)
	if !dedup.Deduplicated || dedup.Attachment.Id != up.Attachment.Id {
		t.Fatalf("expected SHA-256 deduplication reusing %s, got %s", up.Attachment.Id, pretty(dedup))
	}

	// Upload a PNG and a Markdown note to the trip & expense.
	var pngUp mcpserver.UploadAttachmentOutput
	s.ok(tokens["owner"], "upload_attachment", map[string]any{
		"tripId":      tripId,
		"filename":    "qr.png",
		"contentType": "image/png",
		"dataBase64":  base64.StdEncoding.EncodeToString(samplePNG),
		"attachTo":    map[string]any{"type": "lodging", "id": lodgingId},
	}, &pngUp)
	var mdUp mcpserver.UploadAttachmentOutput
	s.ok(tokens["owner"], "upload_attachment", map[string]any{
		"tripId":      tripId,
		"filename":    "notes.md",
		"contentType": "text/markdown",
		"dataBase64":  base64.StdEncoding.EncodeToString(sampleMD),
		"attachTo":    map[string]any{"type": "expense", "id": expenseId},
	}, &mdUp)

	// Verify get_trip exposes attachmentIds on bookings.
	var trip mcpserver.GetTripOutput
	s.ok(tokens["owner"], "get_trip", map[string]any{"tripId": tripId}, &trip)
	if len(trip.Transportations[0].AttachmentIds) != 1 || trip.Transportations[0].AttachmentIds[0] != up.Attachment.Id {
		t.Fatalf("expected transportation attachmentIds, got %+v", trip.Transportations[0].AttachmentIds)
	}
	if len(trip.Activities[0].AttachmentIds) != 1 || trip.Activities[0].AttachmentIds[0] != up.Attachment.Id {
		t.Fatalf("expected activity attachmentIds, got %+v", trip.Activities[0].AttachmentIds)
	}
	if len(trip.Lodgings[0].AttachmentIds) != 1 || trip.Lodgings[0].AttachmentIds[0] != pngUp.Attachment.Id {
		t.Fatalf("expected lodging attachmentIds, got %+v", trip.Lodgings[0].AttachmentIds)
	}

	// list_attachments works for owner, collaborator, and read-only traveller.
	for _, who := range []string{"owner", "collaborator", "traveller"} {
		var listed mcpserver.ListAttachmentsOutput
		s.ok(tokens[who], "list_attachments", map[string]any{"tripId": tripId}, &listed)
		if len(listed.Attachments) != 3 {
			t.Fatalf("%s expected 3 attachments, got %s", who, pretty(listed))
		}
		if len(listed.Attachments[0].AttachedTo) != 2 {
			t.Fatalf("expected PDF linked to 2 entities, got %s", pretty(listed.Attachments[0]))
		}
	}

	// delete_attachment deletes the file and unlinks it from bookings.
	var del mcpserver.DeleteAttachmentOutput
	s.ok(tokens["owner"], "delete_attachment", map[string]any{"tripId": tripId, "attachmentId": up.Attachment.Id}, &del)
	if del.DeletedId != up.Attachment.Id {
		t.Fatalf("unexpected delete output: %s", pretty(del))
	}
	if _, err := s.app.FindRecordById("trip_attachments", up.Attachment.Id); err == nil {
		t.Fatal("deleted attachment should not exist")
	}
	actRec, _ := s.app.FindRecordById("activities", activityId)
	if len(actRec.GetStringSlice("attachmentReferences")) != 0 {
		t.Fatalf("expected attachment reference cleared from activity, got %v", actRec.GetStringSlice("attachmentReferences"))
	}
}

func TestSignedAttachmentUpload(t *testing.T) {
	s := newWritingServer(t)

	// 1. Create a signed upload URL for a PDF attached to the lodging.
	var created mcpserver.CreateAttachmentUploadOutput
	s.ok(tokens["owner"], "create_attachment_upload", map[string]any{
		"tripId":      tripId,
		"filename":    "boarding-pass.pdf",
		"contentType": "application/pdf",
		"sizeBytes":   len(samplePDF2),
		"attachTo":    map[string]any{"type": "lodging", "id": lodgingId},
		"note":        "Signed PUT upload",
	}, &created)
	if created.UploadId == "" || created.Method != http.MethodPut ||
		!strings.HasSuffix(created.UploadUrl, mcpserver.UploadPathPrefix+"/"+created.UploadId) ||
		created.Headers["X-Upload-Token"] == "" || created.Headers["Content-Type"] != "application/pdf" ||
		created.MaxBytes != int64(len(samplePDF2)) {
		t.Fatalf("unexpected create_attachment_upload output: %s", pretty(created))
	}

	// confirm before PUT fails cleanly.
	s.expectToolError(tokens["owner"], "confirm_attachment_upload", map[string]any{
		"tripId": tripId, "uploadId": created.UploadId,
	}, "not been completed yet")

	// Wrong X-Upload-Token -> 401.
	badTokReq := httptest.NewRequest(http.MethodPut, mcpserver.UploadPathPrefix+"/"+created.UploadId, bytes.NewReader(samplePDF2))
	badTokReq.Header.Set("Content-Type", "application/pdf")
	badTokReq.Header.Set("X-Upload-Token", "wrong-token")
	if rec := s.client.Serve(badTokReq); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token should return 401, got %d %s", rec.Code, rec.Body.String())
	}

	// Valid PUT succeeds and auto-registers & links the attachment.
	putReq := httptest.NewRequest(http.MethodPut, mcpserver.UploadPathPrefix+"/"+created.UploadId, bytes.NewReader(samplePDF2))
	putReq.Header.Set("Content-Type", created.Headers["Content-Type"])
	putReq.Header.Set("X-Upload-Token", created.Headers["X-Upload-Token"])
	putRec := s.client.Serve(putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("signed PUT failed: %d %s", putRec.Code, putRec.Body.String())
	}
	var putOut mcpserver.UploadAttachmentOutput
	if err := json.Unmarshal(putRec.Body.Bytes(), &putOut); err != nil {
		t.Fatalf("could not decode PUT response: %v", err)
	}
	if putOut.Attachment.Id == "" || putOut.Attachment.Filename != "boarding-pass.pdf" ||
		putOut.Attachment.SizeBytes != int64(len(samplePDF2)) ||
		len(putOut.Attachment.AttachedTo) != 1 || putOut.Attachment.AttachedTo[0].Id != lodgingId {
		t.Fatalf("unexpected PUT output: %s", pretty(putOut))
	}

	// Replaying the single-use PUT URL fails with 409 Conflict.
	replayReq := httptest.NewRequest(http.MethodPut, mcpserver.UploadPathPrefix+"/"+created.UploadId, bytes.NewReader(samplePDF2))
	replayReq.Header.Set("Content-Type", created.Headers["Content-Type"])
	replayReq.Header.Set("X-Upload-Token", created.Headers["X-Upload-Token"])
	if rec := s.client.Serve(replayReq); rec.Code != http.StatusConflict {
		t.Fatalf("replay PUT should return 409, got %d %s", rec.Code, rec.Body.String())
	}

	// confirm_attachment_upload returns the attachment and can link it to an activity as well.
	var confirmed mcpserver.UploadAttachmentOutput
	s.ok(tokens["owner"], "confirm_attachment_upload", map[string]any{
		"tripId":   tripId,
		"uploadId": created.UploadId,
		"attachTo": map[string]any{"type": "activity", "id": activityId},
	}, &confirmed)
	if confirmed.Attachment.Id != putOut.Attachment.Id || len(confirmed.Attachment.AttachedTo) != 2 {
		t.Fatalf("unexpected confirm output: %s", pretty(confirmed))
	}

	// Another user (collaborator) cannot confirm owner's upload ticket.
	s.expectToolError(tokens["collaborator"], "confirm_attachment_upload", map[string]any{
		"tripId": tripId, "uploadId": created.UploadId,
	}, "not found or expired")

	// Oversized body (> maxBytes) returns 413 Request Entity Too Large.
	var small mcpserver.CreateAttachmentUploadOutput
	s.ok(tokens["owner"], "create_attachment_upload", map[string]any{
		"tripId": tripId, "filename": "small.pdf", "contentType": "application/pdf", "sizeBytes": 10,
	}, &small)
	bigReq := httptest.NewRequest(http.MethodPut, mcpserver.UploadPathPrefix+"/"+small.UploadId, bytes.NewReader(samplePDF2))
	bigReq.Header.Set("Content-Type", "application/pdf")
	bigReq.Header.Set("X-Upload-Token", small.Headers["X-Upload-Token"])
	if rec := s.client.Serve(bigReq); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT should return 413, got %d %s", rec.Code, rec.Body.String())
	}

	// Revoking the MCP token invalidates pending PUT tickets created with it.
	var toRevoke mcpserver.CreateAttachmentUploadOutput
	s.ok(tokens["collaborator"], "create_attachment_upload", map[string]any{
		"tripId": tripId, "filename": "revoked.pdf", "contentType": "application/pdf",
	}, &toRevoke)
	tokRec, _ := s.app.FindFirstRecordByData(mcpserver.TokensCollection, "tokenHash", mcpserver.HashToken(tokens["collaborator"]))
	if err := s.app.Delete(tokRec); err != nil {
		t.Fatal(err)
	}
	revokedReq := httptest.NewRequest(http.MethodPut, mcpserver.UploadPathPrefix+"/"+toRevoke.UploadId, bytes.NewReader(samplePDF))
	revokedReq.Header.Set("Content-Type", "application/pdf")
	revokedReq.Header.Set("X-Upload-Token", toRevoke.Headers["X-Upload-Token"])
	if rec := s.client.Serve(revokedReq); rec.Code != http.StatusUnauthorized {
		t.Fatalf("PUT with revoked MCP token should return 401, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestAttachmentSecurityGuardrails(t *testing.T) {
	s := newWritingServer(t)

	// Filename hygiene.
	for _, bad := range []string{"", "../secret.pdf", "dir/file.pdf", `dir\file.pdf`, "a..b.pdf", "bad\x00name.pdf", "bad\nname.pdf"} {
		s.expectToolError(tokens["owner"], "upload_attachment", map[string]any{
			"tripId": tripId, "filename": bad, "contentType": "application/pdf",
			"dataBase64": base64.StdEncoding.EncodeToString(samplePDF),
		}, "filename")
	}

	// Disallowed MIME types (XSS / scripts / executables).
	for _, badMIME := range []string{"text/html", "image/svg+xml", "application/javascript", "application/octet-stream", "application/x-sh"} {
		s.expectToolError(tokens["owner"], "upload_attachment", map[string]any{
			"tripId": tripId, "filename": "evil.file", "contentType": badMIME,
			"dataBase64": base64.StdEncoding.EncodeToString([]byte("<html><script>alert(1)</script></html>")),
		}, "not allowed")
	}

	// Magic-byte mismatch / spoofing.
	for _, tc := range []struct {
		name, ct string
		data     []byte
		wantErr  string
	}{
		{"HTML claiming PDF", "application/pdf", []byte("<html><body>evil</body></html>"), "do not match"},
		{"HTML claiming text/plain", "text/plain", []byte("<!DOCTYPE html><html><script>alert(1)</script></html>"), "do not match"},
		{"SVG claiming text/plain", "text/plain", []byte("<svg xmlns='http://www.w3.org/2000/svg'><script>alert(1)</script></svg>"), "do not match"},
		{"Shell script claiming text/plain", "text/plain", []byte("#!/bin/sh\nrm -rf /\n"), "do not match"},
		{"Text claiming PNG", "image/png", []byte("not a png at all"), "do not match"},
		{"PNG claiming JPEG", "image/jpeg", samplePNG, "do not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.expectToolError(tokens["owner"], "upload_attachment", map[string]any{
				"tripId": tripId, "filename": "spoof.bin", "contentType": tc.ct,
				"dataBase64": base64.StdEncoding.EncodeToString(tc.data),
			}, tc.wantErr)
		})
	}

	// Cross-trip attachTo IDOR & cross-trip delete_attachment IDOR.
	strangerAct := testutil.CreateRecord(t, s.app, "activities", map[string]any{
		"trip": strangerTripId, "name": strangerSecret, "startDate": "2096-07-02 10:00:00.000Z",
	})
	s.expectToolError(tokens["owner"], "upload_attachment", map[string]any{
		"tripId": tripId, "filename": "ok.pdf", "contentType": "application/pdf",
		"dataBase64": base64.StdEncoding.EncodeToString(samplePDF),
		"attachTo":   map[string]any{"type": "activity", "id": strangerAct.Id},
	}, "not found on this trip")

	strangerAtt := testutil.CreateRecord(t, s.app, "trip_attachments", map[string]any{
		"trip": strangerTripId, "name": strangerSecret + ".pdf",
	})
	s.expectToolError(tokens["owner"], "delete_attachment", map[string]any{
		"tripId": tripId, "attachmentId": strangerAtt.Id,
	}, "attachment not found")
	if _, err := s.app.FindRecordById("trip_attachments", strangerAtt.Id); err != nil {
		t.Fatal("stranger attachment should not have been deleted")
	}

	// Linking a foreign attachment via update_activity is refused.
	s.expectToolError(tokens["owner"], "update_activity", map[string]any{
		"tripId": tripId, "activityId": activityId, "attachmentIds": []string{strangerAtt.Id},
	}, "not found on this trip")
}

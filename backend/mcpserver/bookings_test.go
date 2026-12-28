package mcpserver_test

import (
	"backend/mcpserver"
	"backend/testutil"
	"reflect"
	"strings"
	"testing"
)

func TestLodgingCRUD(t *testing.T) {
	s := newWritingServer(t)

	// Add lodging covering the last night of the seeded trip (June 4-5).
	var added mcpserver.AddLodgingOutput
	s.ok(tokens["collaborator"], "add_lodging", map[string]any{
		"tripId":           tripId,
		"name":             "Hotel Le Marais",
		"type":             "hotel",
		"address":          "12 Rue des Archives, Paris",
		"checkIn":          "2096-06-04T15:00",
		"checkOut":         "2096-06-05T11:00",
		"confirmationCode": "MARAIS-77",
		"link":             "https://example.com/marais",
		"notes":            "Late check-in confirmed",
		"amount":           180,
		"currency":         "eur",
	}, &added)
	if added.Lodging.Id == "" || added.Lodging.Name != "Hotel Le Marais" ||
		added.Lodging.CheckIn != "2096-06-04T15:00" || added.Lodging.CheckOut != "2096-06-05T11:00" ||
		added.Lodging.Timezone != "Europe/Paris" || added.Lodging.ConfirmationCode != "MARAIS-77" ||
		!reflect.DeepEqual(added.Lodging.Cost, &mcpserver.Money{Amount: 180, Currency: "EUR"}) ||
		added.Lodging.Details["notes"] != "Late check-in confirmed" {
		t.Fatalf("unexpected added lodging: %s", pretty(added))
	}

	// Duplicate retry rejected.
	s.expectToolError(tokens["owner"], "add_lodging", map[string]any{
		"tripId": tripId, "name": "hotel le marais", "address": "12 Rue",
		"checkIn": "2096-06-04T15:00", "checkOut": "2096-06-05T11:00",
	}, "already has a lodging")

	// Invalid inputs rejected.
	s.expectToolError(tokens["owner"], "add_lodging", map[string]any{
		"tripId": tripId, "name": "Bad", "address": "1 St",
		"checkIn": "2096-06-04T15:00", "checkOut": "2096-06-04T10:00",
	}, "checkOut must be after checkIn")
	s.expectToolError(tokens["owner"], "add_lodging", map[string]any{
		"tripId": tripId, "name": "Bad", "type": "castle", "address": "1 St",
		"checkIn": "2096-06-04T15:00", "checkOut": "2096-06-05T10:00",
	}, "type must be one of")

	// Update lodging (patch semantics + clear optional fields + clear cost).
	rec, _ := s.app.FindRecordById("lodgings", added.Lodging.Id)
	expId := rec.GetString("expenseId")
	if expId == "" {
		t.Fatal("expected linked expense for lodging")
	}

	var updated mcpserver.UpdateLodgingOutput
	s.ok(tokens["owner"], "update_lodging", map[string]any{
		"tripId":           tripId,
		"lodgingId":        added.Lodging.Id,
		"type":             "vacation_rental",
		"confirmationCode": nil,
		"notes":            nil,
		"link":             nil,
		"amount":           nil,
		"currency":         nil,
	}, &updated)
	if updated.Lodging.Type != "vacation_rental" || updated.Lodging.Name != "Hotel Le Marais" ||
		updated.Lodging.ConfirmationCode != "" || updated.Lodging.Link != "" ||
		updated.Lodging.Cost != nil || updated.Lodging.Details != nil {
		t.Fatalf("unexpected updated lodging: %s", pretty(updated))
	}
	if _, err := s.app.FindRecordById("trip_expenses", expId); err == nil {
		t.Fatal("linked lodging expense should have been removed")
	}

	// Cross-trip IDOR protection.
	strangerLodging := testutil.CreateRecord(t, s.app, "lodgings", map[string]any{
		"trip": strangerTripId, "type": "hotel", "name": strangerSecret, "address": "Secret St",
		"startDate": "2096-07-01 15:00:00.000Z", "endDate": "2096-07-02 11:00:00.000Z",
	})
	s.expectToolError(tokens["owner"], "update_lodging", map[string]any{
		"tripId": tripId, "lodgingId": strangerLodging.Id, "name": "Hacked",
	}, "lodging not found")
	s.expectToolError(tokens["owner"], "delete_lodging", map[string]any{
		"tripId": tripId, "lodgingId": strangerLodging.Id,
	}, "lodging not found")

	// Delete lodging.
	var del mcpserver.DeleteLodgingOutput
	s.ok(tokens["owner"], "delete_lodging", map[string]any{
		"tripId": tripId, "lodgingId": added.Lodging.Id,
	}, &del)
	if del.DeletedId != added.Lodging.Id {
		t.Fatalf("unexpected delete output: %s", pretty(del))
	}
	if _, err := s.app.FindRecordById("lodgings", added.Lodging.Id); err == nil {
		t.Fatal("deleted lodging should not exist")
	}
}

func TestTransportationCRUD(t *testing.T) {
	s := newWritingServer(t)

	// Add a flight with confirmation code, seats, cost, and explicit time zones.
	var added mcpserver.AddTransportationOutput
	s.ok(tokens["collaborator"], "add_transportation", map[string]any{
		"tripId":              tripId,
		"type":                "flight",
		"origin":              "CDG",
		"destination":         "SVQ",
		"departure":           "2096-06-05T08:15",
		"arrival":             "2096-06-05T10:45",
		"originTimezone":      "Europe/Paris",
		"destinationTimezone": "Europe/Madrid",
		"provider":            "Transavia",
		"flightNumber":        "TO 3152",
		"confirmationCode":    "H0NGTUX",
		"seats":               "14A, 14B",
		"notes":               "Terminal 3",
		"link":                "https://www.transavia.com",
		"amount":              240,
		"currency":            "EUR",
	}, &added)
	if added.Transportation.Id == "" || added.Transportation.Type != "flight" ||
		added.Transportation.Origin != "CDG" || added.Transportation.Destination != "SVQ" ||
		added.Transportation.OriginTimezone != "Europe/Paris" || added.Transportation.DestinationTimezone != "Europe/Madrid" ||
		added.Transportation.Details["reservation"] != "H0NGTUX" ||
		added.Transportation.Details["flightNumber"] != "TO 3152" ||
		added.Transportation.Details["provider"] != "Transavia" ||
		added.Transportation.Details["seats"] != "14A, 14B" ||
		!reflect.DeepEqual(added.Transportation.Cost, &mcpserver.Money{Amount: 240, Currency: "EUR"}) {
		t.Fatalf("unexpected added flight: %s", pretty(added))
	}

	// Add a rental car: confirmationCode stored in metadata.confirmationCode, provider in metadata.rentalCompany.
	var rental mcpserver.AddTransportationOutput
	s.ok(tokens["owner"], "add_transportation", map[string]any{
		"tripId":           tripId,
		"type":             "rental_car",
		"origin":           "Seville Airport",
		"destination":      "Seville Airport",
		"departure":        "2096-06-01T10:00",
		"arrival":          "2096-06-05T09:00",
		"provider":         "Sixt",
		"confirmationCode": "SIXT-123",
	}, &rental)
	if rental.Transportation.Details["confirmationCode"] != "SIXT-123" ||
		rental.Transportation.Details["rentalCompany"] != "Sixt" {
		t.Fatalf("unexpected rental car metadata: %s", pretty(rental))
	}

	// Trans-timezone flight where local arrival is earlier than local departure succeeds when instants are valid.
	s.ok(tokens["owner"], "add_transportation", map[string]any{
		"tripId":              tripId,
		"type":                "flight",
		"origin":              "NRT",
		"destination":         "LAX",
		"departure":           "2096-06-05T17:00",
		"arrival":             "2096-06-05T11:00",
		"originTimezone":      "Asia/Tokyo",
		"destinationTimezone": "America/Los_Angeles",
	}, nil)

	// Invalid time order rejected.
	s.expectToolError(tokens["owner"], "add_transportation", map[string]any{
		"tripId": tripId, "type": "flight", "origin": "CDG", "destination": "MAD",
		"departure": "2096-06-05T12:00", "arrival": "2096-06-05T10:00",
		"originTimezone": "Europe/Paris", "destinationTimezone": "Europe/Madrid",
	}, "arrival must not be before departure")
	s.expectToolError(tokens["owner"], "add_transportation", map[string]any{
		"tripId": tripId, "type": "rental_car", "origin": "A", "destination": "A",
		"departure": "2096-06-05T12:00", "arrival": "2096-06-05T10:00",
	}, "arrival must not be before departure")

	// Update flight confirmation code and clear seats/notes/cost.
	var updated mcpserver.UpdateTransportationOutput
	s.ok(tokens["owner"], "update_transportation", map[string]any{
		"tripId":           tripId,
		"transportationId": added.Transportation.Id,
		"confirmationCode": "NEWCODE",
		"seats":            nil,
		"notes":            nil,
		"amount":           nil,
		"currency":         nil,
	}, &updated)
	if updated.Transportation.Details["reservation"] != "NEWCODE" ||
		updated.Transportation.Details["seats"] != nil ||
		updated.Transportation.Details["notes"] != nil ||
		updated.Transportation.Cost != nil {
		t.Fatalf("unexpected updated flight: %s", pretty(updated))
	}

	// Cross-trip IDOR protection.
	strangerTr := testutil.CreateRecord(t, s.app, "transportations", map[string]any{
		"trip": strangerTripId, "type": "train", "origin": strangerSecret, "destination": "B",
		"departureTime": "2096-07-01 09:00:00.000Z", "arrivalTime": "2096-07-01 11:00:00.000Z",
	})
	s.expectToolError(tokens["owner"], "update_transportation", map[string]any{
		"tripId": tripId, "transportationId": strangerTr.Id, "notes": "Hacked",
	}, "transportation not found")
	s.expectToolError(tokens["owner"], "delete_transportation", map[string]any{
		"tripId": tripId, "transportationId": strangerTr.Id,
	}, "transportation not found")

	// Delete transportation.
	var del mcpserver.DeleteTransportationOutput
	s.ok(tokens["owner"], "delete_transportation", map[string]any{
		"tripId": tripId, "transportationId": added.Transportation.Id,
	}, &del)
	if del.DeletedId != added.Transportation.Id {
		t.Fatalf("unexpected delete output: %s", pretty(del))
	}
	if _, err := s.app.FindRecordById("transportations", added.Transportation.Id); err == nil {
		t.Fatal("deleted transportation should not exist")
	}
}

// End-to-end check: resolve all check_trip findings using MCP write tools alone.
func TestCheckTripEndToEndViaMCP(t *testing.T) {
	s := newWritingServer(t)

	// Seeded trip starts with 2 findings: nights_without_lodging (June 4) and flight_without_confirmation (transportId).
	out, kinds := s.check("owner", tripId)
	if len(kinds) != 2 {
		t.Fatalf("expected 2 initial findings, got %s", pretty(out.Findings))
	}

	// 1. Add lodging for night of June 4.
	s.ok(tokens["owner"], "add_lodging", map[string]any{
		"tripId":   tripId,
		"name":     "Last Night Hotel",
		"address":  "5 Rue de la Paix, Paris",
		"checkIn":  "2096-06-04T15:00",
		"checkOut": "2096-06-05T11:00",
	}, nil)

	// 2. Add confirmation code to the existing flight.
	s.ok(tokens["owner"], "update_transportation", map[string]any{
		"tripId":           tripId,
		"transportationId": transportId,
		"confirmationCode": "AF-98765",
	}, nil)

	// Now check_trip should report zero findings!
	out, kinds = s.check("owner", tripId)
	if len(kinds) != 0 {
		t.Fatalf("expected all findings resolved via MCP, remaining: %s (%s)", strings.Join(kinds, ", "), pretty(out.Findings))
	}

	// Also test on a trip with no transportation: add_transportation + add_lodging clears both findings.
	out, kinds = s.check("stranger", strangerTripId)
	if len(kinds) != 2 {
		t.Fatalf("expected 2 findings on strangerTrip, got %v", kinds)
	}
	s.ok(tokens["stranger"], "add_lodging", map[string]any{
		"tripId": strangerTripId, "name": "Cabin", "address": "Woods",
		"checkIn": "2096-07-01T15:00", "checkOut": "2096-07-03T11:00",
	}, nil)
	s.ok(tokens["stranger"], "add_transportation", map[string]any{
		"tripId": strangerTripId, "type": "train", "origin": "City", "destination": "Woods",
		"departure": "2096-07-01T09:00", "arrival": "2096-07-01T12:00",
	}, nil)
	out, kinds = s.check("stranger", strangerTripId)
	if len(kinds) != 0 {
		t.Fatalf("expected 0 findings on strangerTrip after MCP bookings, got %s", pretty(out.Findings))
	}
}

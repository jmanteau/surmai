package mcpserver_test

import (
	"backend/mcpserver"
	"backend/testutil"
	"reflect"
	"strings"
	"testing"
)

func TestUpdateAndDeleteActivity(t *testing.T) {
	s := newWritingServer(t)

	// Patch a few fields; untouched fields (name, address, start) remain intact.
	var updated mcpserver.UpdateActivityOutput
	s.ok(tokens["collaborator"], "update_activity", map[string]any{
		"tripId":           tripId,
		"activityId":       activityId,
		"description":      "Enter via Carousel entrance",
		"confirmationCode": "LV-998",
		"link":             "https://www.louvre.fr",
		"amount":           22,
		"currency":         "eur",
	}, &updated)
	if updated.Activity.Name != "Louvre" || updated.Activity.Address != "Rue de Rivoli" ||
		updated.Activity.Start != "2096-06-02T07:00" || updated.Activity.End != "2096-06-02T10:00" ||
		updated.Activity.Description != "Enter via Carousel entrance" ||
		updated.Activity.ConfirmationCode != "LV-998" ||
		updated.Activity.Link != "https://www.louvre.fr" ||
		!reflect.DeepEqual(updated.Activity.Cost, &mcpserver.Money{Amount: 22, Currency: "EUR"}) {
		t.Fatalf("unexpected updated activity: %s", pretty(updated))
	}

	// Verify linked expense was created.
	rec, _ := s.app.FindRecordById("activities", activityId)
	linkedExpId := rec.GetString("expenseId")
	if linkedExpId == "" {
		t.Fatal("expected linked expense to be created")
	}

	// Update amount alone -> keeps currency EUR and updates the linked expense.
	updated = mcpserver.UpdateActivityOutput{}
	s.ok(tokens["owner"], "update_activity", map[string]any{
		"tripId":     tripId,
		"activityId": activityId,
		"amount":     25,
		"start":      "2096-06-03T09:00",
		"end":        "2096-06-03T12:00",
	}, &updated)
	if updated.Activity.Start != "2096-06-03T09:00" || updated.Activity.End != "2096-06-03T12:00" ||
		!reflect.DeepEqual(updated.Activity.Cost, &mcpserver.Money{Amount: 25, Currency: "EUR"}) {
		t.Fatalf("expected updated cost and times: %s", pretty(updated))
	}
	expRec, err := s.app.FindRecordById("trip_expenses", linkedExpId)
	if err != nil || !strings.Contains(expRec.GetString("cost"), "25") {
		t.Fatalf("linked expense should be updated: %v %v", expRec, err)
	}

	// Explicit null clears optional fields and removes the linked expense.
	updated = mcpserver.UpdateActivityOutput{}
	s.ok(tokens["owner"], "update_activity", map[string]any{
		"tripId":           tripId,
		"activityId":       activityId,
		"end":              nil,
		"address":          nil,
		"description":      nil,
		"link":             nil,
		"confirmationCode": nil,
		"amount":           nil,
		"currency":         nil,
	}, &updated)
	if updated.Activity.End != "" || updated.Activity.Address != "" || updated.Activity.Description != "" ||
		updated.Activity.Link != "" || updated.Activity.ConfirmationCode != "" || updated.Activity.Cost != nil {
		t.Fatalf("expected optional fields cleared: %s", pretty(updated))
	}
	if _, err := s.app.FindRecordById("trip_expenses", linkedExpId); err == nil {
		t.Fatal("linked expense should have been deleted when cost was cleared")
	}

	// Validation & cross-trip IDOR protection.
	strangerAct := testutil.CreateRecord(t, s.app, "activities", map[string]any{
		"trip": strangerTripId, "name": strangerSecret, "startDate": "2096-07-02 10:00:00.000Z",
	})
	for contains, args := range map[string]map[string]any{
		"name cannot be empty":          {"activityId": activityId, "name": nil},
		"start cannot be empty":         {"activityId": activityId, "start": nil},
		"end must not be before start":  {"activityId": activityId, "start": "2096-06-03T14:00", "end": "2096-06-03T13:00"},
		"must be within the trip":       {"activityId": activityId, "start": "2096-06-10T10:00"},
		"web address":                   {"activityId": activityId, "link": "javascript:alert(1)"},
		"not a destination":             {"activityId": activityId, "destination": "Mars"},
		"activity not found":            {"activityId": strangerAct.Id, "name": "Stolen"},
		"pass both amount and currency": {"activityId": activityId, "amount": nil, "currency": "EUR"},
	} {
		result := s.call(tokens["owner"], "update_activity", withTrip(args, tripId))
		if !result.isError || !strings.Contains(result.text, contains) {
			t.Fatalf("update_activity(%v): want error containing %q, got err=%v %q", args, contains, result.isError, result.text)
		}
		mustNotContain(t, "update_activity", result.text+result.raw, strangerSecret)
	}

	// Delete cross-trip activity fails without leaking or deleting it.
	s.expectToolError(tokens["owner"], "delete_activity", map[string]any{"tripId": tripId, "activityId": strangerAct.Id}, "activity not found")
	if _, err := s.app.FindRecordById("activities", strangerAct.Id); err != nil {
		t.Fatal("stranger activity should not have been deleted")
	}

	// Delete activity planned from an idea -> idea becomes unplanned again.
	var planned mcpserver.AddActivityOutput
	s.ok(tokens["owner"], "add_activity", map[string]any{"tripId": tripId, "ideaId": ideaId, "start": "2096-06-03T18:00"}, &planned)

	var del mcpserver.DeleteActivityOutput
	s.ok(tokens["owner"], "delete_activity", map[string]any{"tripId": tripId, "activityId": planned.Activity.Id}, &del)
	if del.TripId != tripId || del.DeletedId != planned.Activity.Id {
		t.Fatalf("unexpected delete output: %s", pretty(del))
	}
	if _, err := s.app.FindRecordById("activities", planned.Activity.Id); err == nil {
		t.Fatal("deleted activity should no longer exist")
	}
	ideaRec, _ := s.app.FindRecordById("trip_list_items", ideaId)
	if ideaRec.GetString("activity") != "" {
		t.Fatalf("expected idea to be unplanned after activity deletion, got activity=%q", ideaRec.GetString("activity"))
	}
}

func TestUpdateAndDeleteListItem(t *testing.T) {
	s := newWritingServer(t)

	// Update todo: add notes, change due date, mark done, assign traveller.
	var out mcpserver.UpdateListItemOutput
	s.ok(tokens["owner"], "update_list_item", map[string]any{
		"tripId":    tripId,
		"list":      "todo",
		"itemId":    todoId,
		"name":      "  Buy  travel insurance ",
		"due":       "2096-05-15",
		"notes":     "Check medical coverage",
		"traveller": "Tia Traveller",
		"done":      true,
	}, &out)
	if out.Item.Name != "Buy travel insurance" || out.Item.Due != "2096-05-15" ||
		out.Item.Notes != "Check medical coverage" || out.Item.Traveller != "Tia Traveller" || !out.Item.Done {
		t.Fatalf("unexpected updated todo: %s", pretty(out))
	}

	// Clear optional fields with null; untouched fields (name, done) stay.
	out = mcpserver.UpdateListItemOutput{}
	s.ok(tokens["owner"], "update_list_item", map[string]any{
		"tripId":    tripId,
		"list":      "todo",
		"itemId":    todoId,
		"due":       nil,
		"notes":     nil,
		"traveller": nil,
	}, &out)
	if out.Item.Name != "Buy travel insurance" || !out.Item.Done ||
		out.Item.Due != "" || out.Item.Notes != "" || out.Item.Traveller != "" {
		t.Fatalf("expected optional fields cleared: %s", pretty(out))
	}

	// Update packing quantity & clear with null.
	out = mcpserver.UpdateListItemOutput{}
	s.ok(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "packing", "itemId": packingId, "quantity": 3,
	}, &out)
	if out.Item.Quantity != 3 {
		t.Fatalf("expected quantity 3, got %s", pretty(out))
	}
	out = mcpserver.UpdateListItemOutput{}
	s.ok(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "packing", "itemId": packingId, "quantity": nil,
	}, &out)
	if out.Item.Quantity != 0 {
		t.Fatalf("expected quantity cleared, got %s", pretty(out))
	}

	// Update idea link & clear with null.
	out = mcpserver.UpdateListItemOutput{}
	s.ok(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "idea", "itemId": ideaId, "link": nil, "notes": "Morning light",
	}, &out)
	if out.Item.Link != "" || out.Item.Notes != "Morning light" {
		t.Fatalf("unexpected updated idea: %s", pretty(out))
	}

	// Mismatched list kind & invalid fields rejected.
	s.expectToolError(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "packing", "itemId": todoId, "name": "Wrong list",
	}, "no such entry")
	s.expectToolError(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "packing", "itemId": packingId, "due": "2096-05-01",
	}, "due is not used")
	s.expectToolError(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "idea", "itemId": ideaId, "done": true,
	}, "idea is not ticked")
	s.expectToolError(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "todo", "itemId": todoId, "name": nil,
	}, "name cannot be empty")

	// Cross-trip IDOR protection.
	strangerItem := testutil.CreateRecord(t, s.app, "trip_list_items", map[string]any{
		"trip": strangerTripId, "kind": "todo", "name": strangerSecret,
	})
	s.expectToolError(tokens["owner"], "update_list_item", map[string]any{
		"tripId": tripId, "list": "todo", "itemId": strangerItem.Id, "name": "Hacked",
	}, "no such entry")
	s.expectToolError(tokens["owner"], "delete_list_item", map[string]any{
		"tripId": tripId, "list": "todo", "itemId": strangerItem.Id,
	}, "no such entry")

	// Delete list item.
	s.expectToolError(tokens["owner"], "delete_list_item", map[string]any{
		"tripId": tripId, "list": "packing", "itemId": todoId,
	}, "no such entry")
	var del mcpserver.DeleteListItemOutput
	s.ok(tokens["owner"], "delete_list_item", map[string]any{
		"tripId": tripId, "list": "todo", "itemId": todoId,
	}, &del)
	if del.DeletedId != todoId {
		t.Fatalf("unexpected delete output: %s", pretty(del))
	}
	if _, err := s.app.FindRecordById("trip_list_items", todoId); err == nil {
		t.Fatal("deleted list item should not exist")
	}
}

func TestSetTripNotes(t *testing.T) {
	s := newWritingServer(t)

	// Full replace with HTML escaping.
	var out mcpserver.SetTripNotesOutput
	s.ok(tokens["collaborator"], "set_trip_notes", map[string]any{
		"tripId": tripId,
		"text":   "Section A: Keep this.\n\nSection B: <script>stale</script>",
	}, &out)
	if !strings.Contains(out.Notes, "Section A: Keep this.") || !strings.Contains(out.Notes, "<script>stale</script>") {
		t.Fatalf("unexpected notes: %s", pretty(out))
	}
	trip, _ := s.app.FindRecordById("trips", tripId)
	if strings.Contains(trip.GetString("notes"), "<script>") {
		t.Fatalf("notes HTML was not escaped: %s", trip.GetString("notes"))
	}

	// Replace one section.
	s.ok(tokens["owner"], "set_trip_notes", map[string]any{
		"tripId":         tripId,
		"replaceSection": "Section B: <script>stale</script>",
		"text":           "Section B: Fresh audit note",
	}, &out)
	if !strings.Contains(out.Notes, "Section A: Keep this.") ||
		!strings.Contains(out.Notes, "Section B: Fresh audit note") ||
		strings.Contains(out.Notes, "stale") {
		t.Fatalf("unexpected notes after replaceSection: %s", pretty(out))
	}

	// Missing section errors cleanly.
	s.expectToolError(tokens["owner"], "set_trip_notes", map[string]any{
		"tripId": tripId, "replaceSection": "Does not exist", "text": "x",
	}, "not found in the trip notes")

	// Ambiguous section errors cleanly.
	s.ok(tokens["owner"], "set_trip_notes", map[string]any{
		"tripId": tripId, "text": "dup line\n\ndup line",
	}, &out)
	s.expectToolError(tokens["owner"], "set_trip_notes", map[string]any{
		"tripId": tripId, "replaceSection": "dup line", "text": "once",
	}, "matched multiple places")

	// Clear all notes.
	s.ok(tokens["owner"], "set_trip_notes", map[string]any{"tripId": tripId, "text": ""}, &out)
	if out.Notes != "" {
		t.Fatalf("expected notes to be cleared, got %q", out.Notes)
	}
}

func TestUpdateAndDeleteExpense(t *testing.T) {
	s := newWritingServer(t)

	var out mcpserver.UpdateExpenseOutput
	s.ok(tokens["collaborator"], "update_expense", map[string]any{
		"tripId":     tripId,
		"expenseId":  expense2Id,
		"name":       "Louvre & Orsay passes",
		"amount":     125.5,
		"occurredOn": "2096-06-03",
		"notes":      "Paid online",
	}, &out)
	if out.Expense.Name != "Louvre & Orsay passes" ||
		!reflect.DeepEqual(out.Expense.Cost, &mcpserver.Money{Amount: 125.5, Currency: "USD"}) ||
		out.Expense.OccurredOn != "2096-06-03" || out.Expense.Notes != "Paid online" ||
		out.Expense.Category != "activities" {
		t.Fatalf("unexpected updated expense: %s", pretty(out))
	}

	// Clear optional fields with null; change currency keeping amount.
	out = mcpserver.UpdateExpenseOutput{}
	s.ok(tokens["owner"], "update_expense", map[string]any{
		"tripId":     tripId,
		"expenseId":  expense2Id,
		"currency":   "eur",
		"category":   "entertainment",
		"occurredOn": nil,
		"notes":      nil,
	}, &out)
	if !reflect.DeepEqual(out.Expense.Cost, &mcpserver.Money{Amount: 125.5, Currency: "EUR"}) ||
		out.Expense.Category != "entertainment" || out.Expense.OccurredOn != "" || out.Expense.Notes != "" {
		t.Fatalf("unexpected expense after clearing fields: %s", pretty(out))
	}

	// Validation & IDOR.
	strangerExp := testutil.CreateRecord(t, s.app, "trip_expenses", map[string]any{
		"trip": strangerTripId, "name": strangerSecret, "cost": map[string]any{"value": 10, "currency": "EUR"},
	})
	s.expectToolError(tokens["owner"], "update_expense", map[string]any{
		"tripId": tripId, "expenseId": expense2Id, "amount": nil,
	}, "cannot be null")
	s.expectToolError(tokens["owner"], "update_expense", map[string]any{
		"tripId": tripId, "expenseId": expense2Id, "category": "nonsense",
	}, "category must be one of")
	s.expectToolError(tokens["owner"], "update_expense", map[string]any{
		"tripId": tripId, "expenseId": strangerExp.Id, "name": "Hacked",
	}, "expense not found")
	s.expectToolError(tokens["owner"], "delete_expense", map[string]any{
		"tripId": tripId, "expenseId": strangerExp.Id,
	}, "expense not found")

	var del mcpserver.DeleteExpenseOutput
	s.ok(tokens["owner"], "delete_expense", map[string]any{"tripId": tripId, "expenseId": expense2Id}, &del)
	if del.DeletedId != expense2Id {
		t.Fatalf("unexpected delete output: %s", pretty(del))
	}
	if _, err := s.app.FindRecordById("trip_expenses", expense2Id); err == nil {
		t.Fatal("deleted expense should not exist")
	}
}

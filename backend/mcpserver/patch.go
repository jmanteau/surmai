package mcpserver

import (
	"backend/expenses"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"reflect"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/google/jsonschema-go/jsonschema"
)

// Nullable distinguishes an omitted JSON field from one explicitly set to null
// or to a value, so update_* tools follow JSON Merge Patch semantics.
type Nullable[T any] struct {
	Set   bool
	Null  bool
	Value T
}

func (n *Nullable[T]) UnmarshalJSON(data []byte) error {
	n.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		n.Null = true
		var zero T
		n.Value = zero
		return nil
	}
	n.Null = false
	return json.Unmarshal(data, &n.Value)
}

var patchTypeSchemas = map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[Nullable[string]]():   {Types: []string{"string", "null"}},
	reflect.TypeFor[Nullable[float64]]():  {Types: []string{"number", "null"}},
	reflect.TypeFor[Nullable[int]]():      {Types: []string{"integer", "null"}},
	reflect.TypeFor[Nullable[bool]]():     {Types: []string{"boolean", "null"}},
	reflect.TypeFor[Nullable[[]string]](): {Types: []string{"array", "null"}, Items: &jsonschema.Schema{Type: "string"}},
}

// patchSchema infers a JSON Schema 2020-12 input schema for a struct that uses
// Nullable fields, allowing each nullable field to be omitted, null, or typed.
func patchSchema[T any]() *jsonschema.Schema {
	schema, err := jsonschema.For[T](&jsonschema.ForOptions{TypeSchemas: patchTypeSchemas})
	if err != nil {
		panic(fmt.Sprintf("mcpserver: invalid patch schema for %T: %v", *new(T), err))
	}
	return schema
}

// plainTextToHTML turns plain text paragraphs separated by blank lines into
// escaped HTML paragraphs, matching add_trip_note.
func plainTextToHTML(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	var out strings.Builder
	for _, paragraph := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
		if paragraph = strings.TrimSpace(paragraph); paragraph != "" {
			out.WriteString("<p>" + strings.ReplaceAll(html.EscapeString(paragraph), "\n", "<br>") + "</p>")
		}
	}
	return out.String()
}

// validateTripAttachments verifies that every attachment id belongs to tripId
// and returns the deduplicated slice in its original order.
func validateTripAttachments(txApp core.App, tripId string, ids []string) ([]string, error) {
	seen := map[string]bool{}
	valid := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errors.New("attachmentIds cannot contain empty values")
		}
		if seen[id] {
			continue
		}
		record, err := txApp.FindRecordById("trip_attachments", id)
		if err != nil || record.GetString("trip") != tripId {
			return nil, fmt.Errorf("attachment %q not found on this trip", id)
		}
		seen[id] = true
		valid = append(valid, id)
	}
	return valid, nil
}

// recordMetadata returns a mutable copy of a record's JSON metadata object.
func recordMetadata(record *core.Record) map[string]any {
	meta := map[string]any{}
	_ = record.UnmarshalJSONField("metadata", &meta)
	if meta == nil {
		meta = map[string]any{}
	}
	return meta
}

// syncLinkedExpense creates, updates, or deletes the trip_expenses record
// linked to a booking when amount or currency is patched.
func syncLinkedExpense(
	txApp core.App,
	tripId string,
	entity *core.Record,
	amount Nullable[float64],
	currency Nullable[string],
	defaultName string,
	category string,
	occurredOn time.Time,
) (map[string]*core.Record, error) {
	index := map[string]*core.Record{}

	// Load existing linked expense if present so toActivity/toLodging/toTransportation sees it.
	var existing *core.Record
	if expId := entity.GetString("expenseId"); expId != "" {
		if rec, err := txApp.FindRecordById("trip_expenses", expId); err == nil && rec.GetString("trip") == tripId {
			existing = rec
			index[rec.Id] = rec
		}
	}

	if !amount.Set && !currency.Set {
		return index, nil
	}

	// Clearing cost explicitly with null
	if amount.Null || currency.Null {
		if (amount.Set && !amount.Null) || (currency.Set && !currency.Null) {
			return nil, errors.New("pass both amount and currency to set a cost, or null to clear it")
		}
		if existing != nil {
			if err := txApp.Delete(existing); err != nil {
				return nil, fmt.Errorf("could not remove the linked expense: %w", err)
			}
			delete(index, existing.Id)
		}
		entity.Set("cost", nil)
		entity.Set("expenseId", "")
		return index, nil
	}

	// Determine effective amount and currency, falling back to current cost when only one was supplied.
	var currentCost *expenses.Cost
	if existing != nil {
		currentCost = expenses.CostOf(existing, "cost")
	}
	if currentCost == nil {
		currentCost = expenses.CostOf(entity, "cost")
	}

	effectiveAmount := amount.Value
	if !amount.Set && currentCost != nil {
		effectiveAmount = currentCost.Value
	}
	effectiveCurrency := currency.Value
	if !currency.Set && currentCost != nil {
		effectiveCurrency = currentCost.Currency
	}

	cost, err := costFrom(effectiveAmount, effectiveCurrency)
	if err != nil {
		return nil, err
	}

	if existing != nil {
		existing.Set("cost", cost)
		if err := txApp.Save(existing); err != nil {
			return nil, fmt.Errorf("could not update the linked expense: %w", err)
		}
		index[existing.Id] = existing
		entity.Set("cost", cost)
		entity.Set("expenseId", existing.Id)
		return index, nil
	}

	expensesCollection, err := txApp.FindCollectionByNameOrId("trip_expenses")
	if err != nil {
		return nil, err
	}
	expense := core.NewRecord(expensesCollection)
	expense.Set("trip", tripId)
	expense.Set("name", defaultName)
	expense.Set("cost", cost)
	if !occurredOn.IsZero() {
		expense.Set("occurredOn", occurredOn)
	}
	expense.Set("category", category)
	if err := txApp.Save(expense); err != nil {
		return nil, fmt.Errorf("could not save the cost: %w", err)
	}
	index[expense.Id] = expense
	entity.Set("cost", cost)
	entity.Set("expenseId", expense.Id)
	return index, nil
}

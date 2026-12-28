package mcpserver

import (
	"backend/access"
	"backend/textmatch"
	"backend/tripdates"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// The write tools for a trip's lists and activities; see write_tools.go for
// who may use them.

const maxListItems = 100

var listKinds = []string{"todo", "packing", "idea"}

// ---- add_list_items

type AddListItemsInput struct {
	TripId string        `json:"tripId" jsonschema:"the trip id, from list_trips"`
	List   string        `json:"list" jsonschema:"todo, packing or idea"`
	Items  []NewListItem `json:"items" jsonschema:"the entries to add, in order, at most 100"`
}

// NewListItem has every field of the three lists. As in the app, each list
// only has a use for some of them.
type NewListItem struct {
	Name      string `json:"name"`
	Quantity  int    `json:"quantity,omitempty" jsonschema:"packing only: how many to pack"`
	Traveller string `json:"traveller,omitempty" jsonschema:"todo and packing only: who does it or packs it, by name as get_trip gives it. Leave out for everyone"`
	Due       string `json:"due,omitempty" jsonschema:"todo only: the day it is due, as YYYY-MM-DD"`
	Link      string `json:"link,omitempty" jsonschema:"idea only: a web address"`
	Notes     string `json:"notes,omitempty" jsonschema:"todo and idea only"`
}

type AddListItemsOutput struct {
	TripId  string     `json:"tripId"`
	Added   []ListItem `json:"added"`
	Skipped []string   `json:"skipped,omitempty" jsonschema:"names left out because they are on the list already"`
}

func addListItems(_ context.Context, c *caller, in AddListItemsInput) (AddListItemsOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return AddListItemsOutput{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.List))
	if !slices.Contains(listKinds, kind) {
		return AddListItemsOutput{}, fmt.Errorf("list must be one of %s", strings.Join(listKinds, ", "))
	}
	if len(in.Items) == 0 || len(in.Items) > maxListItems {
		return AddListItemsOutput{}, fmt.Errorf("items must have between 1 and %d entries", maxListItems)
	}
	names, err := c.travellersOn(trip)
	if err != nil {
		return AddListItemsOutput{}, err
	}
	values := make([]map[string]any, len(in.Items))
	for i, item := range in.Items {
		if values[i], err = item.values(kind, names); err != nil {
			return AddListItemsOutput{}, fmt.Errorf("item %d: %w", i+1, err)
		}
	}

	out := AddListItemsOutput{TripId: trip.Id, Added: []ListItem{}}
	// All of them or none, so that a call that failed can be made again
	err = c.app.RunInTransaction(func(txApp core.App) error {
		collection, err := txApp.FindCollectionByNameOrId("trip_list_items")
		if err != nil {
			return err
		}
		existing, err := txApp.FindAllRecords(collection, dbx.HashExp{"trip": trip.Id, "kind": kind})
		if err != nil {
			return err
		}
		same := func(name, traveller string) string { return textmatch.Fold(name) + "/" + traveller }
		seen := map[string]bool{}
		for _, r := range existing {
			seen[same(r.GetString("name"), r.GetString("traveller"))] = true
		}

		// entries are ordered by when they were added, in milliseconds, as the web app does
		position := time.Now().UnixMilli()
		for i, entry := range values {
			traveller, _ := entry["traveller"].(string)
			name := entry["name"].(string)
			if key := same(name, traveller); seen[key] {
				out.Skipped = append(out.Skipped, name)
				continue
			} else {
				seen[key] = true
			}
			record := core.NewRecord(collection)
			record.Load(entry)
			record.Set("trip", trip.Id)
			record.Set("kind", kind)
			record.Set("position", position+int64(i))
			if err := txApp.Save(record); err != nil {
				return fmt.Errorf("could not save item %d: %w", i+1, err)
			}
			out.Added = append(out.Added, toListItem(record, names))
		}
		return nil
	})
	if err != nil {
		return AddListItemsOutput{}, err
	}
	return out, nil
}

// values checks an entry for a list and gives its fields as they are stored.
func (item NewListItem) values(kind string, names map[string]string) (map[string]any, error) {
	name := strings.Join(strings.Fields(item.Name), " ")
	if name == "" {
		return nil, errors.New("name is required")
	}
	values := map[string]any{"name": name}

	for _, field := range []struct {
		name  string
		given bool
		lists []string
	}{
		{"quantity", item.Quantity != 0, []string{"packing"}},
		{"traveller", item.Traveller != "", []string{"todo", "packing"}},
		{"due", item.Due != "", []string{"todo"}},
		{"link", item.Link != "", []string{"idea"}},
		{"notes", item.Notes != "", []string{"todo", "idea"}},
	} {
		if field.given && !slices.Contains(field.lists, kind) {
			return nil, fmt.Errorf("%s is not used on the %s list, only on: %s", field.name, kind, strings.Join(field.lists, ", "))
		}
	}

	if item.Quantity < 0 || item.Quantity > 999 {
		return nil, errors.New("quantity must be between 1 and 999")
	}
	values["quantity"] = item.Quantity
	if item.Traveller != "" {
		id, err := travellerNamed(item.Traveller, names)
		if err != nil {
			return nil, err
		}
		values["traveller"] = id
	}
	if item.Due != "" {
		day, err := time.Parse(dateLayout, strings.TrimSpace(item.Due))
		if err != nil {
			return nil, fmt.Errorf("due must be YYYY-MM-DD, not %q", item.Due)
		}
		values["due"] = day
	}
	link, err := webAddress(item.Link)
	if err != nil {
		return nil, err
	}
	values["link"] = link
	values["notes"] = strings.TrimSpace(item.Notes)
	return values, nil
}

func travellerNamed(name string, names map[string]string) (string, error) {
	matches, known := []string{}, []string{}
	for id, traveller := range names {
		known = append(known, traveller)
		if textmatch.Fold(traveller) == textmatch.Fold(name) {
			matches = append(matches, id)
		}
	}
	slices.Sort(known)
	switch {
	case len(matches) == 1:
		return matches[0], nil
	case len(matches) > 1:
		return "", fmt.Errorf("there are several travellers named %q on this trip", name)
	case len(known) == 0:
		return "", errors.New("the user cannot see the names of any travellers on this trip, so leave traveller out")
	}
	return "", fmt.Errorf("no traveller on this trip is named %q; it has %s", name, strings.Join(known, ", "))
}

// webAddress refuses a link that is not a web address, as the web app's forms do.
func webAddress(link string) (string, error) {
	link = strings.TrimSpace(link)
	if link == "" {
		return "", nil
	}
	parsed, err := url.Parse(link)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return "", errors.New("link must be a full web address, such as https://example.com")
	}
	return link, nil
}

// ---- check_list_item

type CheckListItemInput struct {
	TripId string `json:"tripId" jsonschema:"the trip id, from list_trips"`
	ItemId string `json:"itemId" jsonschema:"the id of the list entry, from get_trip"`
	Done   bool   `json:"done" jsonschema:"true to tick the entry, false to untick it"`
}

type CheckListItemOutput struct {
	TripId string   `json:"tripId"`
	Item   ListItem `json:"item"`
}

var errItemNotFound = errors.New("there is no such entry on this trip's lists")

func checkListItem(_ context.Context, c *caller, in CheckListItemInput) (CheckListItemOutput, error) {
	trip, err := c.trip(in.TripId)
	if err != nil {
		return CheckListItemOutput{}, err
	}
	names, err := c.travellersOn(trip)
	if err != nil {
		return CheckListItemOutput{}, err
	}

	var item ListItem
	// Read and saved in one transaction, so that nobody else's change to the
	// entry is lost in between
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("trip_list_items", in.ItemId)
		if err != nil || record.GetString("trip") != trip.Id {
			return errItemNotFound
		}
		// The rule lets a traveller tick what is theirs. Only the tick is
		// changed here, as hooks.RestrictListItemUpdate makes sure of for
		// requests to the collection.
		allowed, err := txApp.CanAccessRecord(record, access.RequestInfo(c.user), record.Collection().UpdateRule)
		if err != nil {
			return err
		}
		if !allowed {
			return errors.New("you can only tick what is yours to do or to pack; the trip's owner and collaborators can tick everything")
		}
		if record.GetString("kind") == "idea" {
			return errors.New("an idea is not ticked: it is done once it is planned, with add_activity and its ideaId")
		}
		if record.GetBool("done") != in.Done {
			record.Set("done", in.Done)
			if err := txApp.Save(record); err != nil {
				return fmt.Errorf("could not save the entry: %w", err)
			}
		}
		item = toListItem(record, names)
		return nil
	})
	if err != nil {
		return CheckListItemOutput{}, err
	}
	return CheckListItemOutput{TripId: trip.Id, Item: item}, nil
}

// ---- add_activity

type AddActivityInput struct {
	TripId           string  `json:"tripId" jsonschema:"the trip id, from list_trips"`
	Name             string  `json:"name,omitempty" jsonschema:"what the activity is. Required, unless ideaId is given"`
	Start            string  `json:"start" jsonschema:"when it starts, as YYYY-MM-DDTHH:MM in the local time of the place, without a UTC offset"`
	End              string  `json:"end,omitempty" jsonschema:"when it ends, in the same form. Leave out when it is not known"`
	Address          string  `json:"address,omitempty" jsonschema:"where it is"`
	Destination      string  `json:"destination,omitempty" jsonschema:"the trip destination it is in, by name, which gives it its time zone. Leave out when the trip has only one"`
	Description      string  `json:"description,omitempty" jsonschema:"plain text"`
	ConfirmationCode string  `json:"confirmationCode,omitempty"`
	Link             string  `json:"link,omitempty" jsonschema:"a web address"`
	Amount           float64  `json:"amount,omitempty" jsonschema:"what it costs, which is added to the trip's expenses. Leave out when it is not known"`
	Currency         string   `json:"currency,omitempty" jsonschema:"the ISO 4217 currency code of amount, such as EUR"`
	IdeaId           string   `json:"ideaId,omitempty" jsonschema:"the id of the entry of the trip's idea list this plans, from get_trip. Its name, link and notes are used where those are left out here"`
	AttachmentIds    []string `json:"attachmentIds,omitempty" jsonschema:"ids of attachments already on this trip to link to the activity"`
}

type AddActivityOutput struct {
	TripId   string   `json:"tripId"`
	Activity Activity `json:"activity"`
}

func planActivity(_ context.Context, c *caller, in AddActivityInput) (AddActivityOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return AddActivityOutput{}, err
	}
	start, end, err := activityTimes(in, trip, zone(c.user))
	if err != nil {
		return AddActivityOutput{}, err
	}
	place, err := destinationNamed(trip, in.Destination)
	if err != nil {
		return AddActivityOutput{}, err
	}
	link, err := webAddress(in.Link)
	if err != nil {
		return AddActivityOutput{}, err
	}
	var cost map[string]any
	if in.Amount != 0 || in.Currency != "" {
		if cost, err = costFrom(in.Amount, in.Currency); err != nil {
			return AddActivityOutput{}, err
		}
	}
	name, description := strings.TrimSpace(in.Name), strings.TrimSpace(in.Description)

	var saved Activity
	err = c.app.RunInTransaction(func(txApp core.App) error {
		var idea *core.Record
		if in.IdeaId != "" {
			var err error
			if idea, err = txApp.FindRecordById("trip_list_items", in.IdeaId); err != nil || idea.GetString("trip") != trip.Id || idea.GetString("kind") != "idea" {
				return errors.New("there is no such entry on this trip's idea list")
			}
			if idea.GetString("activity") != "" {
				return errors.New("this idea is already planned as an activity")
			}
			name = firstOf(name, idea.GetString("name"))
			description = firstOf(description, idea.GetString("notes"))
			link = firstOf(link, idea.GetString("link"))
		}
		if name == "" {
			return errors.New("name is required")
		}

		// a call that is made again, because its answer was lost, does not add it twice
		sameTime, err := txApp.FindAllRecords("activities", dbx.HashExp{"trip": trip.Id, "startDate": start.Format(types.DefaultDateLayout)})
		if err != nil {
			return err
		}
		if slices.ContainsFunc(sameTime, func(r *core.Record) bool { return textmatch.Fold(r.GetString("name")) == textmatch.Fold(name) }) {
			return errors.New("the trip already has an activity with this name at this time")
		}

		index := map[string]*core.Record{}
		collection, err := txApp.FindCollectionByNameOrId("activities")
		if err != nil {
			return err
		}
		activity := core.NewRecord(collection)
		if cost != nil {
			// the expense that the web app's activity form makes
			expenses, err := txApp.FindCollectionByNameOrId("trip_expenses")
			if err != nil {
				return err
			}
			expense := core.NewRecord(expenses)
			expense.Set("trip", trip.Id)
			expense.Set("name", "Activity: "+name)
			expense.Set("cost", cost)
			expense.Set("occurredOn", start)
			expense.Set("category", "activities")
			if err := txApp.Save(expense); err != nil {
				return fmt.Errorf("could not save the cost: %w", err)
			}
			activity.Set("cost", cost)
			activity.Set("expenseId", expense.Id)
			index[expense.Id] = expense
		}
		activity.Set("trip", trip.Id)
		activity.Set("name", name)
		activity.Set("description", description)
		activity.Set("address", strings.TrimSpace(in.Address))
		activity.Set("confirmationCode", strings.TrimSpace(in.ConfirmationCode))
		activity.Set("link", link)
		activity.Set("startDate", start)
		if !end.IsZero() {
			activity.Set("endDate", end)
		}
		if place != nil {
			activity.Set("metadata", map[string]any{"place": place})
		}
		if len(in.AttachmentIds) > 0 {
			validAttachments, err := validateTripAttachments(txApp, trip.Id, in.AttachmentIds)
			if err != nil {
				return err
			}
			activity.Set("attachmentReferences", validAttachments)
		}
		if err := txApp.Save(activity); err != nil {
			return fmt.Errorf("could not save the activity: %w", err)
		}
		if idea != nil {
			idea.Set("activity", activity.Id)
			if err := txApp.Save(idea); err != nil {
				return fmt.Errorf("could not mark the idea as planned: %w", err)
			}
		}
		saved = toActivity(activity, index)
		return nil
	})
	if err != nil {
		return AddActivityOutput{}, err
	}
	return AddActivityOutput{TripId: trip.Id, Activity: saved}, nil
}

// activityTimes reads the times of an activity and keeps them to the trip's
// days, as the web app's form does. That also catches a wrong year.
func activityTimes(in AddActivityInput, trip *core.Record, loc *time.Location) (start, end time.Time, err error) {
	if start, err = parseLocal("start", in.Start); err != nil {
		return start, end, err
	}
	if in.End != "" {
		if end, err = parseLocal("end", in.End); err != nil {
			return start, end, err
		}
	}
	if err = validateActivityRange(start, end, trip, loc); err != nil {
		return start, end, err
	}
	return start, end, nil
}

func validateActivityRange(start, end time.Time, trip *core.Record, loc *time.Location) error {
	if !end.IsZero() && end.Before(start) {
		return errors.New("end must not be before start")
	}
	first, last, ok := tripdates.Days(trip, loc)
	if !ok || first.IsZero() || last.IsZero() {
		return nil
	}
	afterTrip := tripdates.Day(last).AddDate(0, 0, 1)
	if start.Before(tripdates.Day(first)) || !start.Before(afterTrip) || (!end.IsZero() && !end.Before(afterTrip)) {
		return fmt.Errorf("the activity must be within the trip, which is from %s to %s", dayString(first), dayString(last))
	}
	return nil
}

// ---- update_activity

type UpdateActivityInput struct {
	TripId           string              `json:"tripId" jsonschema:"the trip id, from list_trips"`
	ActivityId       string              `json:"activityId" jsonschema:"the id of the activity to update, from get_trip"`
	Name             Nullable[string]    `json:"name,omitempty" jsonschema:"what the activity is"`
	Start            Nullable[string]    `json:"start,omitempty" jsonschema:"when it starts, as YYYY-MM-DDTHH:MM in the local time of the place, without a UTC offset"`
	End              Nullable[string]    `json:"end,omitempty" jsonschema:"when it ends, as YYYY-MM-DDTHH:MM, or null to clear"`
	Destination      Nullable[string]    `json:"destination,omitempty" jsonschema:"the trip destination it is in, by name, or null to clear"`
	Address          Nullable[string]    `json:"address,omitempty" jsonschema:"where it is, or null to clear"`
	Description      Nullable[string]    `json:"description,omitempty" jsonschema:"plain text, or null to clear"`
	Link             Nullable[string]    `json:"link,omitempty" jsonschema:"a web address, or null to clear"`
	ConfirmationCode Nullable[string]    `json:"confirmationCode,omitempty" jsonschema:"booking or ticket confirmation code, or null to clear"`
	Amount           Nullable[float64]   `json:"amount,omitempty" jsonschema:"what it costs (updates the linked expense), or null to clear the cost"`
	Currency         Nullable[string]    `json:"currency,omitempty" jsonschema:"ISO 4217 currency code of amount, or null to clear the cost"`
	AttachmentIds    Nullable[[]string]  `json:"attachmentIds,omitempty" jsonschema:"ids of attachments on this trip to link to the activity, or null to clear"`
}

type UpdateActivityOutput struct {
	TripId   string   `json:"tripId"`
	Activity Activity `json:"activity"`
}

var errActivityNotFound = errors.New("activity not found on this trip")

func updateActivity(_ context.Context, c *caller, in UpdateActivityInput) (UpdateActivityOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return UpdateActivityOutput{}, err
	}

	var saved Activity
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("activities", strings.TrimSpace(in.ActivityId))
		if err != nil || record.GetString("trip") != trip.Id {
			return errActivityNotFound
		}

		if in.Name.Set {
			if in.Name.Null || strings.TrimSpace(in.Name.Value) == "" {
				return errors.New("name cannot be empty")
			}
			record.Set("name", strings.TrimSpace(in.Name.Value))
		}

		start := record.GetDateTime("startDate").Time()
		end := record.GetDateTime("endDate").Time()
		timesChanged := false
		if in.Start.Set {
			if in.Start.Null || strings.TrimSpace(in.Start.Value) == "" {
				return errors.New("start cannot be empty")
			}
			parsed, err := parseLocal("start", in.Start.Value)
			if err != nil {
				return err
			}
			start = parsed
			record.Set("startDate", start)
			timesChanged = true
		}
		if in.End.Set {
			if in.End.Null || strings.TrimSpace(in.End.Value) == "" {
				end = time.Time{}
				record.Set("endDate", "")
			} else {
				parsed, err := parseLocal("end", in.End.Value)
				if err != nil {
					return err
				}
				end = parsed
				record.Set("endDate", end)
			}
			timesChanged = true
		}
		if timesChanged {
			if err := validateActivityRange(start, end, trip, zone(c.user)); err != nil {
				return err
			}
		}

		if in.Destination.Set {
			meta := recordMetadata(record)
			if in.Destination.Null || strings.TrimSpace(in.Destination.Value) == "" {
				delete(meta, "place")
			} else {
				place, err := destinationNamed(trip, in.Destination.Value)
				if err != nil {
					return err
				}
				meta["place"] = place
			}
			record.Set("metadata", meta)
		}

		if in.Address.Set {
			if in.Address.Null {
				record.Set("address", "")
			} else {
				record.Set("address", strings.TrimSpace(in.Address.Value))
			}
		}
		if in.Description.Set {
			if in.Description.Null {
				record.Set("description", "")
			} else {
				record.Set("description", strings.TrimSpace(in.Description.Value))
			}
		}
		if in.ConfirmationCode.Set {
			if in.ConfirmationCode.Null {
				record.Set("confirmationCode", "")
			} else {
				record.Set("confirmationCode", strings.TrimSpace(in.ConfirmationCode.Value))
			}
		}
		if in.Link.Set {
			if in.Link.Null {
				record.Set("link", "")
			} else {
				link, err := webAddress(in.Link.Value)
				if err != nil {
					return err
				}
				record.Set("link", link)
			}
		}
		if in.AttachmentIds.Set {
			if in.AttachmentIds.Null || len(in.AttachmentIds.Value) == 0 {
				record.Set("attachmentReferences", []string{})
			} else {
				validAttachments, err := validateTripAttachments(txApp, trip.Id, in.AttachmentIds.Value)
				if err != nil {
					return err
				}
				record.Set("attachmentReferences", validAttachments)
			}
		}

		index, err := syncLinkedExpense(
			txApp, trip.Id, record, in.Amount, in.Currency,
			"Activity: "+record.GetString("name"), "activities", start,
		)
		if err != nil {
			return err
		}

		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save the activity: %w", err)
		}
		saved = toActivity(record, index)
		return nil
	})
	if err != nil {
		return UpdateActivityOutput{}, err
	}
	return UpdateActivityOutput{TripId: trip.Id, Activity: saved}, nil
}

// ---- delete_activity

type DeleteActivityInput struct {
	TripId     string `json:"tripId" jsonschema:"the trip id, from list_trips"`
	ActivityId string `json:"activityId" jsonschema:"the id of the activity to delete, from get_trip"`
}

type DeleteActivityOutput struct {
	TripId    string `json:"tripId"`
	DeletedId string `json:"deletedId"`
}

func deleteActivity(_ context.Context, c *caller, in DeleteActivityInput) (DeleteActivityOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return DeleteActivityOutput{}, err
	}

	id := strings.TrimSpace(in.ActivityId)
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("activities", id)
		if err != nil || record.GetString("trip") != trip.Id {
			return errActivityNotFound
		}
		if err := txApp.Delete(record); err != nil {
			return fmt.Errorf("could not delete the activity: %w", err)
		}
		return nil
	})
	if err != nil {
		return DeleteActivityOutput{}, err
	}
	return DeleteActivityOutput{TripId: trip.Id, DeletedId: id}, nil
}

// ---- update_list_item

type UpdateListItemInput struct {
	TripId    string           `json:"tripId" jsonschema:"the trip id, from list_trips"`
	List      string           `json:"list" jsonschema:"todo, packing or idea"`
	ItemId    string           `json:"itemId" jsonschema:"the id of the list entry, from get_trip"`
	Name      Nullable[string] `json:"name,omitempty" jsonschema:"the entry name"`
	Notes     Nullable[string] `json:"notes,omitempty" jsonschema:"todo and idea only: notes, or null to clear"`
	Link      Nullable[string] `json:"link,omitempty" jsonschema:"idea only: a web address, or null to clear"`
	Due       Nullable[string] `json:"due,omitempty" jsonschema:"todo only: the day it is due as YYYY-MM-DD, or null to clear"`
	Quantity  Nullable[int]    `json:"quantity,omitempty" jsonschema:"packing only: how many to pack (1-999), or null to clear"`
	Traveller Nullable[string] `json:"traveller,omitempty" jsonschema:"todo and packing only: traveller name, or null for everyone"`
	Done      Nullable[bool]   `json:"done,omitempty" jsonschema:"todo and packing only: true to tick, false to untick"`
}

type UpdateListItemOutput struct {
	TripId string   `json:"tripId"`
	Item   ListItem `json:"item"`
}

func updateListItem(_ context.Context, c *caller, in UpdateListItemInput) (UpdateListItemOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return UpdateListItemOutput{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.List))
	if !slices.Contains(listKinds, kind) {
		return UpdateListItemOutput{}, fmt.Errorf("list must be one of %s", strings.Join(listKinds, ", "))
	}

	for _, field := range []struct {
		name  string
		given bool
		lists []string
	}{
		{"quantity", in.Quantity.Set, []string{"packing"}},
		{"traveller", in.Traveller.Set, []string{"todo", "packing"}},
		{"due", in.Due.Set, []string{"todo"}},
		{"link", in.Link.Set, []string{"idea"}},
		{"notes", in.Notes.Set, []string{"todo", "idea"}},
	} {
		if field.given && !slices.Contains(field.lists, kind) {
			return UpdateListItemOutput{}, fmt.Errorf("%s is not used on the %s list, only on: %s", field.name, kind, strings.Join(field.lists, ", "))
		}
	}
	if in.Done.Set {
		if kind == "idea" {
			return UpdateListItemOutput{}, errors.New("an idea is not ticked: it is done once it is planned, with add_activity and its ideaId")
		}
		if in.Done.Null {
			return UpdateListItemOutput{}, errors.New("done must be true or false")
		}
	}

	names, err := c.travellersOn(trip)
	if err != nil {
		return UpdateListItemOutput{}, err
	}

	var updated ListItem
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("trip_list_items", strings.TrimSpace(in.ItemId))
		if err != nil || record.GetString("trip") != trip.Id || record.GetString("kind") != kind {
			return errItemNotFound
		}

		if in.Name.Set {
			if in.Name.Null {
				return errors.New("name cannot be empty")
			}
			name := strings.Join(strings.Fields(in.Name.Value), " ")
			if name == "" {
				return errors.New("name cannot be empty")
			}
			record.Set("name", name)
		}
		if in.Notes.Set {
			if in.Notes.Null {
				record.Set("notes", "")
			} else {
				record.Set("notes", strings.TrimSpace(in.Notes.Value))
			}
		}
		if in.Link.Set {
			if in.Link.Null {
				record.Set("link", "")
			} else {
				link, err := webAddress(in.Link.Value)
				if err != nil {
					return err
				}
				record.Set("link", link)
			}
		}
		if in.Due.Set {
			if in.Due.Null || strings.TrimSpace(in.Due.Value) == "" {
				record.Set("due", "")
			} else {
				day, err := time.Parse(dateLayout, strings.TrimSpace(in.Due.Value))
				if err != nil {
					return fmt.Errorf("due must be YYYY-MM-DD, not %q", in.Due.Value)
				}
				record.Set("due", day)
			}
		}
		if in.Quantity.Set {
			if in.Quantity.Null || in.Quantity.Value == 0 {
				record.Set("quantity", 0)
			} else if in.Quantity.Value < 0 || in.Quantity.Value > 999 {
				return errors.New("quantity must be between 1 and 999")
			} else {
				record.Set("quantity", in.Quantity.Value)
			}
		}
		if in.Traveller.Set {
			if in.Traveller.Null || strings.TrimSpace(in.Traveller.Value) == "" {
				record.Set("traveller", "")
			} else {
				id, err := travellerNamed(in.Traveller.Value, names)
				if err != nil {
					return err
				}
				record.Set("traveller", id)
			}
		}
		if in.Done.Set {
			record.Set("done", in.Done.Value)
		}

		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save the entry: %w", err)
		}
		updated = toListItem(record, names)
		return nil
	})
	if err != nil {
		return UpdateListItemOutput{}, err
	}
	return UpdateListItemOutput{TripId: trip.Id, Item: updated}, nil
}

// ---- delete_list_item

type DeleteListItemInput struct {
	TripId string `json:"tripId" jsonschema:"the trip id, from list_trips"`
	List   string `json:"list" jsonschema:"todo, packing or idea"`
	ItemId string `json:"itemId" jsonschema:"the id of the list entry to delete, from get_trip"`
}

type DeleteListItemOutput struct {
	TripId    string `json:"tripId"`
	DeletedId string `json:"deletedId"`
}

func deleteListItem(_ context.Context, c *caller, in DeleteListItemInput) (DeleteListItemOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return DeleteListItemOutput{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.List))
	if !slices.Contains(listKinds, kind) {
		return DeleteListItemOutput{}, fmt.Errorf("list must be one of %s", strings.Join(listKinds, ", "))
	}

	id := strings.TrimSpace(in.ItemId)
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("trip_list_items", id)
		if err != nil || record.GetString("trip") != trip.Id || record.GetString("kind") != kind {
			return errItemNotFound
		}
		if err := txApp.Delete(record); err != nil {
			return fmt.Errorf("could not delete the entry: %w", err)
		}
		return nil
	})
	if err != nil {
		return DeleteListItemOutput{}, err
	}
	return DeleteListItemOutput{TripId: trip.Id, DeletedId: id}, nil
}

// parseLocal reads a local time in the form the tools give them in, which is
// stored as if it were UTC.
func parseLocal(field, value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	for _, layout := range []string{localLayout, "2006-01-02T15:04:05", "2006-01-02 15:04"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%s must be a local time as YYYY-MM-DDTHH:MM, without a UTC offset, not %q", field, value)
}

// destinationNamed returns the trip's destination with a name, as the trip
// holds it, for the activity's metadata. The web app's form saves it there
// too, and the activity's time zone comes from it.
func destinationNamed(trip *core.Record, name string) (map[string]any, error) {
	var places []map[string]any
	_ = trip.UnmarshalJSONField("destinations", &places)

	if strings.TrimSpace(name) == "" {
		if len(places) == 1 {
			return places[0], nil
		}
		return nil, nil
	}
	known := []string{}
	for _, place := range places {
		placeName, _ := place["name"].(string)
		country, _ := place["countryName"].(string)
		// list_trips gives a destination with its country
		if wanted := textmatch.Fold(name); wanted == textmatch.Fold(placeName) || wanted == textmatch.Fold(placeName+", "+country) {
			return place, nil
		}
		known = append(known, placeName)
	}
	if len(known) == 0 {
		return nil, errors.New("the trip has no destinations, so leave destination out")
	}
	return nil, fmt.Errorf("%q is not a destination of this trip; it has %s", name, strings.Join(known, ", "))
}

func firstOf(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

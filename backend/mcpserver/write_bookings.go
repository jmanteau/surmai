package mcpserver

import (
	"backend/localtime"
	"backend/textmatch"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// The write tools for lodgings and transportations; see write_tools.go for who
// may use them.

var (
	LodgingTypes        = []string{"hotel", "home", "vacation_rental", "camp_site"}
	TransportationTypes = []string{"flight", "car", "bus", "boat", "train", "rental_car", "bike", "parking"}
)

var (
	errLodgingNotFound        = errors.New("lodging not found on this trip")
	errTransportationNotFound = errors.New("transportation not found on this trip")
)

// ---- add_lodging

type AddLodgingInput struct {
	TripId           string   `json:"tripId" jsonschema:"the trip id, from list_trips"`
	Name             string   `json:"name" jsonschema:"name of the hotel, rental or home"`
	Type             string   `json:"type,omitempty" jsonschema:"hotel, home, vacation_rental or camp_site. Defaults to hotel"`
	Address          string   `json:"address" jsonschema:"street address or location of the lodging"`
	CheckIn          string   `json:"checkIn" jsonschema:"check-in local time as YYYY-MM-DDTHH:MM, without a UTC offset"`
	CheckOut         string   `json:"checkOut" jsonschema:"check-out local time as YYYY-MM-DDTHH:MM, without a UTC offset"`
	Destination      string   `json:"destination,omitempty" jsonschema:"the trip destination it is in, by name, which gives it its time zone. Leave out when the trip has only one"`
	ConfirmationCode string   `json:"confirmationCode,omitempty"`
	Link             string   `json:"link,omitempty" jsonschema:"a web address"`
	Notes            string   `json:"notes,omitempty" jsonschema:"plain text notes about the stay"`
	Amount           float64  `json:"amount,omitempty" jsonschema:"what it costs, which is added to the trip's expenses"`
	Currency         string   `json:"currency,omitempty" jsonschema:"the ISO 4217 currency code of amount, such as EUR"`
	AttachmentIds    []string `json:"attachmentIds,omitempty" jsonschema:"ids of attachments already on this trip to link to the lodging"`
}

type AddLodgingOutput struct {
	TripId  string  `json:"tripId"`
	Lodging Lodging `json:"lodging"`
}

func createLodging(_ context.Context, c *caller, in AddLodgingInput) (AddLodgingOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return AddLodgingOutput{}, err
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		return AddLodgingOutput{}, errors.New("name is required")
	}
	address := strings.TrimSpace(in.Address)
	if address == "" {
		return AddLodgingOutput{}, errors.New("address is required")
	}
	kind := strings.ToLower(strings.TrimSpace(in.Type))
	if kind == "" {
		kind = "hotel"
	}
	if !slices.Contains(LodgingTypes, kind) {
		return AddLodgingOutput{}, fmt.Errorf("type must be one of %s", strings.Join(LodgingTypes, ", "))
	}

	checkIn, err := parseLocal("checkIn", in.CheckIn)
	if err != nil {
		return AddLodgingOutput{}, err
	}
	checkOut, err := parseLocal("checkOut", in.CheckOut)
	if err != nil {
		return AddLodgingOutput{}, err
	}
	if !checkOut.After(checkIn) {
		return AddLodgingOutput{}, errors.New("checkOut must be after checkIn")
	}

	place, err := destinationNamed(trip, in.Destination)
	if err != nil {
		return AddLodgingOutput{}, err
	}
	link, err := webAddress(in.Link)
	if err != nil {
		return AddLodgingOutput{}, err
	}
	var cost map[string]any
	if in.Amount != 0 || in.Currency != "" {
		if cost, err = costFrom(in.Amount, in.Currency); err != nil {
			return AddLodgingOutput{}, err
		}
	}

	var saved Lodging
	err = c.app.RunInTransaction(func(txApp core.App) error {
		sameStart, err := txApp.FindAllRecords("lodgings", dbx.HashExp{"trip": trip.Id, "startDate": checkIn.Format(types.DefaultDateLayout)})
		if err != nil {
			return err
		}
		if slices.ContainsFunc(sameStart, func(r *core.Record) bool {
			return textmatch.Fold(r.GetString("name")) == textmatch.Fold(name)
		}) {
			return errors.New("the trip already has a lodging with this name checking in at this time")
		}

		collection, err := txApp.FindCollectionByNameOrId("lodgings")
		if err != nil {
			return err
		}
		lodging := core.NewRecord(collection)
		index := map[string]*core.Record{}
		if cost != nil {
			expenses, err := txApp.FindCollectionByNameOrId("trip_expenses")
			if err != nil {
				return err
			}
			expense := core.NewRecord(expenses)
			expense.Set("trip", trip.Id)
			expense.Set("name", "Lodging: "+name)
			expense.Set("cost", cost)
			expense.Set("occurredOn", checkIn)
			expense.Set("category", "lodging")
			if err := txApp.Save(expense); err != nil {
				return fmt.Errorf("could not save the cost: %w", err)
			}
			lodging.Set("cost", cost)
			lodging.Set("expenseId", expense.Id)
			index[expense.Id] = expense
		}

		lodging.Set("trip", trip.Id)
		lodging.Set("type", kind)
		lodging.Set("name", name)
		lodging.Set("address", address)
		lodging.Set("startDate", checkIn)
		lodging.Set("endDate", checkOut)
		lodging.Set("confirmationCode", strings.TrimSpace(in.ConfirmationCode))
		lodging.Set("link", link)

		meta := map[string]any{}
		if place != nil {
			meta["place"] = place
		}
		if notes := strings.TrimSpace(in.Notes); notes != "" {
			meta["notes"] = notes
		}
		if len(meta) > 0 {
			lodging.Set("metadata", meta)
		}

		if len(in.AttachmentIds) > 0 {
			validAttachments, err := validateTripAttachments(txApp, trip.Id, in.AttachmentIds)
			if err != nil {
				return err
			}
			lodging.Set("attachmentReferences", validAttachments)
		}

		if err := txApp.Save(lodging); err != nil {
			return fmt.Errorf("could not save the lodging: %w", err)
		}
		saved = toLodging(lodging, index)
		return nil
	})
	if err != nil {
		return AddLodgingOutput{}, err
	}
	return AddLodgingOutput{TripId: trip.Id, Lodging: saved}, nil
}

// ---- update_lodging

type UpdateLodgingInput struct {
	TripId           string             `json:"tripId" jsonschema:"the trip id, from list_trips"`
	LodgingId        string             `json:"lodgingId" jsonschema:"the id of the lodging to update, from get_trip"`
	Name             Nullable[string]   `json:"name,omitempty" jsonschema:"name of the lodging"`
	Type             Nullable[string]   `json:"type,omitempty" jsonschema:"hotel, home, vacation_rental or camp_site"`
	Address          Nullable[string]   `json:"address,omitempty" jsonschema:"address of the lodging"`
	CheckIn          Nullable[string]   `json:"checkIn,omitempty" jsonschema:"check-in local time as YYYY-MM-DDTHH:MM"`
	CheckOut         Nullable[string]   `json:"checkOut,omitempty" jsonschema:"check-out local time as YYYY-MM-DDTHH:MM"`
	Destination      Nullable[string]   `json:"destination,omitempty" jsonschema:"the trip destination it is in, by name, or null to clear"`
	ConfirmationCode Nullable[string]   `json:"confirmationCode,omitempty" jsonschema:"confirmation code, or null to clear"`
	Link             Nullable[string]   `json:"link,omitempty" jsonschema:"a web address, or null to clear"`
	Notes            Nullable[string]   `json:"notes,omitempty" jsonschema:"plain text notes, or null to clear"`
	Amount           Nullable[float64]  `json:"amount,omitempty" jsonschema:"what it costs (updates linked expense), or null to clear"`
	Currency         Nullable[string]   `json:"currency,omitempty" jsonschema:"ISO 4217 currency code of amount, or null to clear"`
	AttachmentIds    Nullable[[]string] `json:"attachmentIds,omitempty" jsonschema:"ids of attachments on this trip to link, or null to clear"`
}

type UpdateLodgingOutput struct {
	TripId  string  `json:"tripId"`
	Lodging Lodging `json:"lodging"`
}

func updateLodging(_ context.Context, c *caller, in UpdateLodgingInput) (UpdateLodgingOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return UpdateLodgingOutput{}, err
	}

	var saved Lodging
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("lodgings", strings.TrimSpace(in.LodgingId))
		if err != nil || record.GetString("trip") != trip.Id {
			return errLodgingNotFound
		}

		if in.Name.Set {
			if in.Name.Null || strings.TrimSpace(in.Name.Value) == "" {
				return errors.New("name cannot be empty")
			}
			record.Set("name", strings.TrimSpace(in.Name.Value))
		}
		if in.Type.Set {
			if in.Type.Null {
				return errors.New("type cannot be null")
			}
			kind := strings.ToLower(strings.TrimSpace(in.Type.Value))
			if !slices.Contains(LodgingTypes, kind) {
				return fmt.Errorf("type must be one of %s", strings.Join(LodgingTypes, ", "))
			}
			record.Set("type", kind)
		}
		if in.Address.Set {
			if in.Address.Null || strings.TrimSpace(in.Address.Value) == "" {
				return errors.New("address cannot be empty")
			}
			record.Set("address", strings.TrimSpace(in.Address.Value))
		}

		checkIn := record.GetDateTime("startDate").Time()
		checkOut := record.GetDateTime("endDate").Time()
		timesChanged := false
		if in.CheckIn.Set {
			if in.CheckIn.Null || strings.TrimSpace(in.CheckIn.Value) == "" {
				return errors.New("checkIn cannot be empty")
			}
			parsed, err := parseLocal("checkIn", in.CheckIn.Value)
			if err != nil {
				return err
			}
			checkIn = parsed
			record.Set("startDate", checkIn)
			timesChanged = true
		}
		if in.CheckOut.Set {
			if in.CheckOut.Null || strings.TrimSpace(in.CheckOut.Value) == "" {
				return errors.New("checkOut cannot be empty")
			}
			parsed, err := parseLocal("checkOut", in.CheckOut.Value)
			if err != nil {
				return err
			}
			checkOut = parsed
			record.Set("endDate", checkOut)
			timesChanged = true
		}
		if timesChanged && !checkOut.After(checkIn) {
			return errors.New("checkOut must be after checkIn")
		}

		meta := recordMetadata(record)
		metaChanged := false
		if in.Destination.Set {
			if in.Destination.Null || strings.TrimSpace(in.Destination.Value) == "" {
				delete(meta, "place")
			} else {
				place, err := destinationNamed(trip, in.Destination.Value)
				if err != nil {
					return err
				}
				meta["place"] = place
			}
			metaChanged = true
		}
		if in.Notes.Set {
			if in.Notes.Null || strings.TrimSpace(in.Notes.Value) == "" {
				delete(meta, "notes")
			} else {
				meta["notes"] = strings.TrimSpace(in.Notes.Value)
			}
			metaChanged = true
		}
		if metaChanged {
			record.Set("metadata", meta)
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
			"Lodging: "+record.GetString("name"), "lodging", checkIn,
		)
		if err != nil {
			return err
		}

		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save the lodging: %w", err)
		}
		saved = toLodging(record, index)
		return nil
	})
	if err != nil {
		return UpdateLodgingOutput{}, err
	}
	return UpdateLodgingOutput{TripId: trip.Id, Lodging: saved}, nil
}

// ---- delete_lodging

type DeleteLodgingInput struct {
	TripId    string `json:"tripId" jsonschema:"the trip id, from list_trips"`
	LodgingId string `json:"lodgingId" jsonschema:"the id of the lodging to delete, from get_trip"`
}

type DeleteLodgingOutput struct {
	TripId    string `json:"tripId"`
	DeletedId string `json:"deletedId"`
}

func deleteLodging(_ context.Context, c *caller, in DeleteLodgingInput) (DeleteLodgingOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return DeleteLodgingOutput{}, err
	}

	id := strings.TrimSpace(in.LodgingId)
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("lodgings", id)
		if err != nil || record.GetString("trip") != trip.Id {
			return errLodgingNotFound
		}
		if err := txApp.Delete(record); err != nil {
			return fmt.Errorf("could not delete the lodging: %w", err)
		}
		return nil
	})
	if err != nil {
		return DeleteLodgingOutput{}, err
	}
	return DeleteLodgingOutput{TripId: trip.Id, DeletedId: id}, nil
}

// ---- add_transportation

type AddTransportationInput struct {
	TripId              string   `json:"tripId" jsonschema:"the trip id, from list_trips"`
	Type                string   `json:"type" jsonschema:"flight, train, bus, boat, car, rental_car, bike or parking"`
	Origin              string   `json:"origin" jsonschema:"departure airport code (e.g. CDG), station, city or pickup location"`
	Destination         string   `json:"destination" jsonschema:"arrival airport code (e.g. SVQ), station, city or drop-off location"`
	Departure           string   `json:"departure" jsonschema:"departure or pickup local time as YYYY-MM-DDTHH:MM, without a UTC offset"`
	Arrival             string   `json:"arrival" jsonschema:"arrival or drop-off local time as YYYY-MM-DDTHH:MM, without a UTC offset"`
	OriginTimezone      string   `json:"originTimezone,omitempty" jsonschema:"optional IANA time zone of the origin, such as Europe/Paris"`
	DestinationTimezone string   `json:"destinationTimezone,omitempty" jsonschema:"optional IANA time zone of the destination, such as Europe/Madrid"`
	Provider            string   `json:"provider,omitempty" jsonschema:"airline, rail operator, carrier or rental company"`
	FlightNumber        string   `json:"flightNumber,omitempty" jsonschema:"flight or train number, such as AF 1234"`
	ConfirmationCode    string   `json:"confirmationCode,omitempty" jsonschema:"booking reference, PNR or confirmation code"`
	Seats               string   `json:"seats,omitempty" jsonschema:"seat assignment(s)"`
	Notes               string   `json:"notes,omitempty" jsonschema:"plain text notes"`
	Link                string   `json:"link,omitempty" jsonschema:"a web address"`
	Amount              float64  `json:"amount,omitempty" jsonschema:"what it costs, which is added to the trip's expenses"`
	Currency            string   `json:"currency,omitempty" jsonschema:"the ISO 4217 currency code of amount, such as EUR"`
	AttachmentIds       []string `json:"attachmentIds,omitempty" jsonschema:"ids of attachments already on this trip to link to the transportation"`
}

type AddTransportationOutput struct {
	TripId         string         `json:"tripId"`
	Transportation Transportation `json:"transportation"`
}

func createTransportation(_ context.Context, c *caller, in AddTransportationInput) (AddTransportationOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return AddTransportationOutput{}, err
	}

	kind := strings.ToLower(strings.TrimSpace(in.Type))
	if !slices.Contains(TransportationTypes, kind) {
		return AddTransportationOutput{}, fmt.Errorf("type must be one of %s", strings.Join(TransportationTypes, ", "))
	}
	origin := strings.TrimSpace(in.Origin)
	if origin == "" {
		return AddTransportationOutput{}, errors.New("origin is required")
	}
	dest := strings.TrimSpace(in.Destination)
	if dest == "" {
		return AddTransportationOutput{}, errors.New("destination is required")
	}

	departure, err := parseLocal("departure", in.Departure)
	if err != nil {
		return AddTransportationOutput{}, err
	}
	arrival, err := parseLocal("arrival", in.Arrival)
	if err != nil {
		return AddTransportationOutput{}, err
	}

	originTZ := strings.TrimSpace(in.OriginTimezone)
	if originTZ != "" && !localtime.Valid(originTZ) {
		return AddTransportationOutput{}, fmt.Errorf("originTimezone %q is not a valid IANA time zone", originTZ)
	}
	destTZ := strings.TrimSpace(in.DestinationTimezone)
	if destTZ != "" && !localtime.Valid(destTZ) {
		return AddTransportationOutput{}, fmt.Errorf("destinationTimezone %q is not a valid IANA time zone", destTZ)
	}
	if err := validateTransportationOrder(kind, departure, arrival, originTZ, destTZ); err != nil {
		return AddTransportationOutput{}, err
	}

	link, err := webAddress(in.Link)
	if err != nil {
		return AddTransportationOutput{}, err
	}
	var cost map[string]any
	if in.Amount != 0 || in.Currency != "" {
		if cost, err = costFrom(in.Amount, in.Currency); err != nil {
			return AddTransportationOutput{}, err
		}
	}

	var saved Transportation
	err = c.app.RunInTransaction(func(txApp core.App) error {
		sameDep, err := txApp.FindAllRecords("transportations", dbx.HashExp{
			"trip":          trip.Id,
			"type":          kind,
			"departureTime": departure.Format(types.DefaultDateLayout),
		})
		if err != nil {
			return err
		}
		if slices.ContainsFunc(sameDep, func(r *core.Record) bool {
			return textmatch.Fold(r.GetString("origin")) == textmatch.Fold(origin) &&
				textmatch.Fold(r.GetString("destination")) == textmatch.Fold(dest)
		}) {
			return errors.New("the trip already has this transportation at this departure time")
		}

		collection, err := txApp.FindCollectionByNameOrId("transportations")
		if err != nil {
			return err
		}
		record := core.NewRecord(collection)
		index := map[string]*core.Record{}
		if cost != nil {
			expenses, err := txApp.FindCollectionByNameOrId("trip_expenses")
			if err != nil {
				return err
			}
			expense := core.NewRecord(expenses)
			expense.Set("trip", trip.Id)
			expense.Set("name", transportationExpenseName(kind, origin, dest, strings.TrimSpace(in.Provider)))
			expense.Set("cost", cost)
			expense.Set("occurredOn", departure)
			expense.Set("category", "transportation")
			if err := txApp.Save(expense); err != nil {
				return fmt.Errorf("could not save the cost: %w", err)
			}
			record.Set("cost", cost)
			record.Set("expenseId", expense.Id)
			index[expense.Id] = expense
		}

		record.Set("trip", trip.Id)
		record.Set("type", kind)
		record.Set("origin", origin)
		record.Set("destination", dest)
		record.Set("departureTime", departure)
		record.Set("arrivalTime", arrival)
		record.Set("link", link)
		if originTZ != "" {
			record.Set("departureTimezone", originTZ)
		}
		if destTZ != "" {
			record.Set("arrivalTimezone", destTZ)
		}

		meta := map[string]any{}
		setTransportationMetaField(meta, kind, "provider", strings.TrimSpace(in.Provider))
		setTransportationMetaField(meta, kind, "confirmationCode", strings.TrimSpace(in.ConfirmationCode))
		if fn := strings.TrimSpace(in.FlightNumber); fn != "" {
			meta["flightNumber"] = fn
		}
		if seats := strings.TrimSpace(in.Seats); seats != "" {
			meta["seats"] = seats
		}
		if notes := strings.TrimSpace(in.Notes); notes != "" {
			meta["notes"] = notes
		}
		if kind == "flight" {
			if ap := lookupAirportMetadata(txApp, origin); ap != nil {
				meta["origin"] = ap
			}
			if ap := lookupAirportMetadata(txApp, dest); ap != nil {
				meta["destination"] = ap
			}
		} else {
			if p, err := destinationNamed(trip, origin); err == nil && p != nil {
				meta["origin"] = p
			}
			if p, err := destinationNamed(trip, dest); err == nil && p != nil {
				meta["destination"] = p
			}
		}
		if len(meta) > 0 {
			record.Set("metadata", meta)
		}

		if len(in.AttachmentIds) > 0 {
			validAttachments, err := validateTripAttachments(txApp, trip.Id, in.AttachmentIds)
			if err != nil {
				return err
			}
			record.Set("attachmentReferences", validAttachments)
		}

		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save the transportation: %w", err)
		}
		saved = toTransportation(record, index)
		return nil
	})
	if err != nil {
		return AddTransportationOutput{}, err
	}
	return AddTransportationOutput{TripId: trip.Id, Transportation: saved}, nil
}

// ---- update_transportation

type UpdateTransportationInput struct {
	TripId              string             `json:"tripId" jsonschema:"the trip id, from list_trips"`
	TransportationId    string             `json:"transportationId" jsonschema:"the id of the transportation to update, from get_trip"`
	Type                Nullable[string]   `json:"type,omitempty" jsonschema:"flight, train, bus, boat, car, rental_car, bike or parking"`
	Origin              Nullable[string]   `json:"origin,omitempty" jsonschema:"departure location or airport code"`
	Destination         Nullable[string]   `json:"destination,omitempty" jsonschema:"arrival location or airport code"`
	Departure           Nullable[string]   `json:"departure,omitempty" jsonschema:"departure local time as YYYY-MM-DDTHH:MM"`
	Arrival             Nullable[string]   `json:"arrival,omitempty" jsonschema:"arrival local time as YYYY-MM-DDTHH:MM"`
	OriginTimezone      Nullable[string]   `json:"originTimezone,omitempty" jsonschema:"IANA time zone of the origin, or null to re-resolve"`
	DestinationTimezone Nullable[string]   `json:"destinationTimezone,omitempty" jsonschema:"IANA time zone of the destination, or null to re-resolve"`
	Provider            Nullable[string]   `json:"provider,omitempty" jsonschema:"carrier or rental company, or null to clear"`
	FlightNumber        Nullable[string]   `json:"flightNumber,omitempty" jsonschema:"flight or train number, or null to clear"`
	ConfirmationCode    Nullable[string]   `json:"confirmationCode,omitempty" jsonschema:"booking reference or confirmation code, or null to clear"`
	Seats               Nullable[string]   `json:"seats,omitempty" jsonschema:"seat assignment(s), or null to clear"`
	Notes               Nullable[string]   `json:"notes,omitempty" jsonschema:"plain text notes, or null to clear"`
	Link                Nullable[string]   `json:"link,omitempty" jsonschema:"a web address, or null to clear"`
	Amount              Nullable[float64]  `json:"amount,omitempty" jsonschema:"what it costs (updates linked expense), or null to clear"`
	Currency            Nullable[string]   `json:"currency,omitempty" jsonschema:"ISO 4217 currency code of amount, or null to clear"`
	AttachmentIds       Nullable[[]string] `json:"attachmentIds,omitempty" jsonschema:"ids of attachments on this trip to link, or null to clear"`
}

type UpdateTransportationOutput struct {
	TripId         string         `json:"tripId"`
	Transportation Transportation `json:"transportation"`
}

func updateTransportation(_ context.Context, c *caller, in UpdateTransportationInput) (UpdateTransportationOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return UpdateTransportationOutput{}, err
	}

	var saved Transportation
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("transportations", strings.TrimSpace(in.TransportationId))
		if err != nil || record.GetString("trip") != trip.Id {
			return errTransportationNotFound
		}

		kind := record.GetString("type")
		if in.Type.Set {
			if in.Type.Null {
				return errors.New("type cannot be null")
			}
			nextKind := strings.ToLower(strings.TrimSpace(in.Type.Value))
			if !slices.Contains(TransportationTypes, nextKind) {
				return fmt.Errorf("type must be one of %s", strings.Join(TransportationTypes, ", "))
			}
			kind = nextKind
			record.Set("type", kind)
		}
		if in.Origin.Set {
			if in.Origin.Null || strings.TrimSpace(in.Origin.Value) == "" {
				return errors.New("origin cannot be empty")
			}
			record.Set("origin", strings.TrimSpace(in.Origin.Value))
		}
		if in.Destination.Set {
			if in.Destination.Null || strings.TrimSpace(in.Destination.Value) == "" {
				return errors.New("destination cannot be empty")
			}
			record.Set("destination", strings.TrimSpace(in.Destination.Value))
		}

		departure := record.GetDateTime("departureTime").Time()
		arrival := record.GetDateTime("arrivalTime").Time()
		timesChanged := false
		if in.Departure.Set {
			if in.Departure.Null || strings.TrimSpace(in.Departure.Value) == "" {
				return errors.New("departure cannot be empty")
			}
			parsed, err := parseLocal("departure", in.Departure.Value)
			if err != nil {
				return err
			}
			departure = parsed
			record.Set("departureTime", departure)
			timesChanged = true
		}
		if in.Arrival.Set {
			if in.Arrival.Null || strings.TrimSpace(in.Arrival.Value) == "" {
				return errors.New("arrival cannot be empty")
			}
			parsed, err := parseLocal("arrival", in.Arrival.Value)
			if err != nil {
				return err
			}
			arrival = parsed
			record.Set("arrivalTime", arrival)
			timesChanged = true
		}

		originTZ := record.GetString("departureTimezone")
		destTZ := record.GetString("arrivalTimezone")
		if in.OriginTimezone.Set {
			if in.OriginTimezone.Null || strings.TrimSpace(in.OriginTimezone.Value) == "" {
				originTZ = ""
				record.Set("departureTimezone", "")
			} else {
				tz := strings.TrimSpace(in.OriginTimezone.Value)
				if !localtime.Valid(tz) {
					return fmt.Errorf("originTimezone %q is not a valid IANA time zone", tz)
				}
				originTZ = tz
				record.Set("departureTimezone", tz)
			}
			timesChanged = true
		}
		if in.DestinationTimezone.Set {
			if in.DestinationTimezone.Null || strings.TrimSpace(in.DestinationTimezone.Value) == "" {
				destTZ = ""
				record.Set("arrivalTimezone", "")
			} else {
				tz := strings.TrimSpace(in.DestinationTimezone.Value)
				if !localtime.Valid(tz) {
					return fmt.Errorf("destinationTimezone %q is not a valid IANA time zone", tz)
				}
				destTZ = tz
				record.Set("arrivalTimezone", tz)
			}
			timesChanged = true
		}
		if timesChanged {
			if err := validateTransportationOrder(kind, departure, arrival, originTZ, destTZ); err != nil {
				return err
			}
		}

		meta := recordMetadata(record)
		metaChanged := false
		if in.Provider.Set {
			if in.Provider.Null || strings.TrimSpace(in.Provider.Value) == "" {
				delete(meta, "provider")
				delete(meta, "rentalCompany")
			} else {
				setTransportationMetaField(meta, kind, "provider", strings.TrimSpace(in.Provider.Value))
			}
			metaChanged = true
		}
		if in.ConfirmationCode.Set {
			if in.ConfirmationCode.Null || strings.TrimSpace(in.ConfirmationCode.Value) == "" {
				delete(meta, "reservation")
				delete(meta, "confirmationCode")
			} else {
				setTransportationMetaField(meta, kind, "confirmationCode", strings.TrimSpace(in.ConfirmationCode.Value))
			}
			metaChanged = true
		}
		if in.FlightNumber.Set {
			if in.FlightNumber.Null || strings.TrimSpace(in.FlightNumber.Value) == "" {
				delete(meta, "flightNumber")
			} else {
				meta["flightNumber"] = strings.TrimSpace(in.FlightNumber.Value)
			}
			metaChanged = true
		}
		if in.Seats.Set {
			if in.Seats.Null || strings.TrimSpace(in.Seats.Value) == "" {
				delete(meta, "seats")
			} else {
				meta["seats"] = strings.TrimSpace(in.Seats.Value)
			}
			metaChanged = true
		}
		if in.Notes.Set {
			if in.Notes.Null || strings.TrimSpace(in.Notes.Value) == "" {
				delete(meta, "notes")
			} else {
				meta["notes"] = strings.TrimSpace(in.Notes.Value)
			}
			metaChanged = true
		}
		if in.Origin.Set && kind == "flight" {
			if ap := lookupAirportMetadata(txApp, record.GetString("origin")); ap != nil {
				meta["origin"] = ap
				metaChanged = true
			}
		}
		if in.Destination.Set && kind == "flight" {
			if ap := lookupAirportMetadata(txApp, record.GetString("destination")); ap != nil {
				meta["destination"] = ap
				metaChanged = true
			}
		}
		if metaChanged {
			record.Set("metadata", meta)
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

		provider, _ := meta["provider"].(string)
		if provider == "" {
			provider, _ = meta["rentalCompany"].(string)
		}
		index, err := syncLinkedExpense(
			txApp, trip.Id, record, in.Amount, in.Currency,
			transportationExpenseName(kind, record.GetString("origin"), record.GetString("destination"), provider),
			"transportation", departure,
		)
		if err != nil {
			return err
		}

		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save the transportation: %w", err)
		}
		saved = toTransportation(record, index)
		return nil
	})
	if err != nil {
		return UpdateTransportationOutput{}, err
	}
	return UpdateTransportationOutput{TripId: trip.Id, Transportation: saved}, nil
}

// ---- delete_transportation

type DeleteTransportationInput struct {
	TripId           string `json:"tripId" jsonschema:"the trip id, from list_trips"`
	TransportationId string `json:"transportationId" jsonschema:"the id of the transportation to delete, from get_trip"`
}

type DeleteTransportationOutput struct {
	TripId    string `json:"tripId"`
	DeletedId string `json:"deletedId"`
}

func deleteTransportation(_ context.Context, c *caller, in DeleteTransportationInput) (DeleteTransportationOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return DeleteTransportationOutput{}, err
	}

	id := strings.TrimSpace(in.TransportationId)
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("transportations", id)
		if err != nil || record.GetString("trip") != trip.Id {
			return errTransportationNotFound
		}
		if err := txApp.Delete(record); err != nil {
			return fmt.Errorf("could not delete the transportation: %w", err)
		}
		return nil
	})
	if err != nil {
		return DeleteTransportationOutput{}, err
	}
	return DeleteTransportationOutput{TripId: trip.Id, DeletedId: id}, nil
}

// ---- helpers

func validateTransportationOrder(kind string, departure, arrival time.Time, originTZ, destTZ string) error {
	if originTZ != "" && destTZ != "" {
		depAt, ok1 := localtime.Instant(departure, originTZ)
		arrAt, ok2 := localtime.Instant(arrival, destTZ)
		if ok1 && ok2 && arrAt.Before(depAt) {
			return errors.New("arrival must not be before departure")
		}
		return nil
	}
	// Same-zone modes (rental car, parking, car, bike) cannot arrive before departure in local time.
	if slices.Contains([]string{"rental_car", "parking", "car", "bike"}, kind) && arrival.Before(departure) {
		return errors.New("arrival must not be before departure")
	}
	return nil
}

func setTransportationMetaField(meta map[string]any, kind, field, value string) {
	if value == "" {
		return
	}
	switch field {
	case "confirmationCode":
		// Matches Surmai's forms and check_trip: flights/trains/etc use metadata.reservation,
		// while rental_car and parking use metadata.confirmationCode.
		if kind == "rental_car" || kind == "parking" {
			meta["confirmationCode"] = value
			delete(meta, "reservation")
		} else {
			meta["reservation"] = value
			delete(meta, "confirmationCode")
		}
	case "provider":
		if kind == "rental_car" {
			meta["rentalCompany"] = value
			delete(meta, "provider")
		} else {
			meta["provider"] = value
			delete(meta, "rentalCompany")
		}
	}
}

func transportationExpenseName(kind, origin, destination, provider string) string {
	switch kind {
	case "flight":
		return fmt.Sprintf("Flight: %s to %s", origin, destination)
	case "rental_car":
		if provider != "" {
			return "Car Rental: " + provider
		}
		return fmt.Sprintf("Car Rental: %s", origin)
	default:
		return fmt.Sprintf("Transportation: %s -> %s", origin, destination)
	}
}

func lookupAirportMetadata(app core.App, code string) map[string]any {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) != 3 {
		return nil
	}
	record, err := app.FindFirstRecordByData("airports", "iataCode", code)
	if err != nil || record == nil {
		return nil
	}
	return map[string]any{
		"id":       record.Id,
		"name":     record.GetString("name"),
		"iataCode": record.GetString("iataCode"),
		"timezone": record.GetString("timezone"),
	}
}

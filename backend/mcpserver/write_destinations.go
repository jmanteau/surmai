package mcpserver

import (
	"backend/textmatch"
	bt "backend/types"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/security"
)

// The write tools for a trip's destinations (ordered stops/steps); see
// write_tools.go for who may use them.

// Destination is one stop on a trip.
type Destination struct {
	Id          string `json:"id"`
	Name        string `json:"name"`
	StateName   string `json:"stateName,omitempty"`
	CountryName string `json:"countryName,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
	Latitude    string `json:"latitude,omitempty"`
	Longitude   string `json:"longitude,omitempty"`
}

func toDestination(d bt.Destination) Destination {
	return Destination{
		Id:          d.Id,
		Name:        d.Name,
		StateName:   d.StateName,
		CountryName: d.CountryName,
		Timezone:    d.TimeZone,
		Latitude:    d.Latitude,
		Longitude:   d.Longitude,
	}
}

func formatDestination(d bt.Destination) string {
	if d.CountryName != "" && d.CountryName != d.Name {
		return d.Name + ", " + d.CountryName
	}
	return d.Name
}

// ---- add_destination

type AddDestinationInput struct {
	TripId    string   `json:"tripId" jsonschema:"the trip id, from list_trips"`
	Name      string   `json:"name" jsonschema:"the city or place name, such as Ronda"`
	Country   string   `json:"country,omitempty" jsonschema:"country name or two-letter ISO code, such as Spain or ES; used to pick between places with the same name or stored on a custom place"`
	State     string   `json:"state,omitempty" jsonschema:"state, region or province name or code, such as Málaga; used to pick between places with the same name or stored on a custom place"`
	Latitude  *float64 `json:"latitude,omitempty" jsonschema:"latitude in decimal degrees (-90 to 90), used when the place is not in Surmai's places database"`
	Longitude *float64 `json:"longitude,omitempty" jsonschema:"longitude in decimal degrees (-180 to 180), used when the place is not in Surmai's places database"`
	After     string   `json:"after,omitempty" jsonschema:"name of an existing destination on the trip to insert after; leave out to add at the end"`
	Before    string   `json:"before,omitempty" jsonschema:"name of an existing destination on the trip to insert before; leave out to add at the end"`
	Position  int      `json:"position,omitempty" jsonschema:"1-based position in the trip's destinations (1 is first); leave out to add at the end"`
}

type AddDestinationOutput struct {
	TripId       string      `json:"tripId"`
	Destination  Destination `json:"destination"`
	Destinations []string    `json:"destinations" jsonschema:"the trip's destinations in order after the change"`
}

func addDestination(_ context.Context, c *caller, in AddDestinationInput) (AddDestinationOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return AddDestinationOutput{}, err
	}

	name := strings.Join(strings.Fields(in.Name), " ")
	if name == "" {
		return AddDestinationOutput{}, errors.New("name is required")
	}

	after := strings.TrimSpace(in.After)
	before := strings.TrimSpace(in.Before)
	placements := 0
	if after != "" {
		placements++
	}
	if before != "" {
		placements++
	}
	if in.Position != 0 {
		placements++
	}
	if placements > 1 {
		return AddDestinationOutput{}, errors.New("pass at most one of after, before, or position")
	}
	if in.Position < 0 {
		return AddDestinationOutput{}, errors.New("position must be at least 1")
	}

	lat, lon, err := validateCoordinates(in.Latitude, in.Longitude)
	if err != nil {
		return AddDestinationOutput{}, err
	}

	dest, err := resolveDestination(c.app, name, strings.TrimSpace(in.Country), strings.TrimSpace(in.State), lat, lon)
	if err != nil {
		return AddDestinationOutput{}, err
	}

	var out AddDestinationOutput
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("trips", trip.Id)
		if err != nil {
			return err
		}

		var existing []bt.Destination
		_ = record.UnmarshalJSONField("destinations", &existing)

		if hasDestination(existing, dest) {
			return fmt.Errorf("%q is already a destination on this trip", formatDestination(dest))
		}

		idx := len(existing)
		switch {
		case in.Position > 0:
			if in.Position > len(existing)+1 {
				return fmt.Errorf("position %d is out of range (must be between 1 and %d)", in.Position, len(existing)+1)
			}
			idx = in.Position - 1
		case after != "":
			matchIdx, err := findDestinationIndex(existing, after)
			if err != nil {
				return err
			}
			idx = matchIdx + 1
		case before != "":
			matchIdx, err := findDestinationIndex(existing, before)
			if err != nil {
				return err
			}
			idx = matchIdx
		}

		updated := slices.Insert(existing, idx, dest)
		record.Set("destinations", updated)
		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save the trip: %w", err)
		}

		// Read back so fields filled by record hooks (such as timezone) are returned.
		var saved []bt.Destination
		_ = record.UnmarshalJSONField("destinations", &saved)
		savedDest := dest
		if idx < len(saved) {
			savedDest = saved[idx]
		}
		out = AddDestinationOutput{
			TripId:       record.Id,
			Destination:  toDestination(savedDest),
			Destinations: destinationNames(record),
		}
		return nil
	})
	if err != nil {
		return AddDestinationOutput{}, err
	}
	return out, nil
}

// ---- remove_destination

type RemoveDestinationInput struct {
	TripId      string `json:"tripId" jsonschema:"the trip id, from list_trips"`
	Destination string `json:"destination" jsonschema:"the destination to remove, by name (such as Ronda or Ronda, Spain)"`
}

type RemoveDestinationOutput struct {
	TripId       string      `json:"tripId"`
	Removed      Destination `json:"removed"`
	Destinations []string    `json:"destinations" jsonschema:"the trip's remaining destinations in order"`
}

func removeDestination(_ context.Context, c *caller, in RemoveDestinationInput) (RemoveDestinationOutput, error) {
	trip, err := c.writableTrip(in.TripId)
	if err != nil {
		return RemoveDestinationOutput{}, err
	}

	target := strings.TrimSpace(in.Destination)
	if target == "" {
		return RemoveDestinationOutput{}, errors.New("destination is required")
	}

	var out RemoveDestinationOutput
	err = c.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("trips", trip.Id)
		if err != nil {
			return err
		}

		var existing []bt.Destination
		_ = record.UnmarshalJSONField("destinations", &existing)

		idx, err := findDestinationIndex(existing, target)
		if err != nil {
			return err
		}

		removed := existing[idx]
		updated := slices.Delete(existing, idx, idx+1)
		if updated == nil {
			updated = []bt.Destination{}
		}
		record.Set("destinations", updated)
		if err := txApp.Save(record); err != nil {
			return fmt.Errorf("could not save the trip: %w", err)
		}

		out = RemoveDestinationOutput{
			TripId:       record.Id,
			Removed:      toDestination(removed),
			Destinations: destinationNames(record),
		}
		return nil
	})
	if err != nil {
		return RemoveDestinationOutput{}, err
	}
	return out, nil
}

// ---- helpers

func validateCoordinates(lat, lon *float64) (string, string, error) {
	if (lat == nil) != (lon == nil) {
		return "", "", errors.New("latitude and longitude must be given together")
	}
	if lat == nil {
		return "", "", nil
	}
	if math.IsNaN(*lat) || math.IsInf(*lat, 0) || *lat < -90 || *lat > 90 {
		return "", "", errors.New("latitude must be between -90 and 90")
	}
	if math.IsNaN(*lon) || math.IsInf(*lon, 0) || *lon < -180 || *lon > 180 {
		return "", "", errors.New("longitude must be between -180 and 180")
	}
	return strconv.FormatFloat(*lat, 'f', -1, 64), strconv.FormatFloat(*lon, 'f', -1, 64), nil
}

// resolveDestination looks up the place in Surmai's places collection and falls
// back to a custom destination entry (matching the web app's "Create New Entry").
func resolveDestination(app core.App, name, country, state, lat, lon string) (bt.Destination, error) {
	folded := textmatch.Fold(name)
	records, err := app.FindAllRecords("places", dbx.NewExp(
		"LOWER(name) = {:lower} OR LOWER(asciiName) = {:folded}",
		dbx.Params{"lower": strings.ToLower(name), "folded": folded},
	))
	if err != nil {
		return bt.Destination{}, fmt.Errorf("could not search places: %w", err)
	}

	countryFold := textmatch.Fold(country)
	stateFold := textmatch.Fold(state)

	var matches []*core.Record
	for _, r := range records {
		if textmatch.Fold(r.GetString("name")) != folded && textmatch.Fold(r.GetString("asciiName")) != folded {
			continue
		}
		if countryFold != "" &&
			textmatch.Fold(r.GetString("countryName")) != countryFold &&
			textmatch.Fold(r.GetString("countryCode")) != countryFold {
			continue
		}
		if stateFold != "" &&
			textmatch.Fold(r.GetString("stateName")) != stateFold &&
			textmatch.Fold(r.GetString("stateCode")) != stateFold {
			continue
		}
		matches = append(matches, r)
	}

	if len(matches) == 1 {
		r := matches[0]
		dest := bt.Destination{
			Id:          r.Id,
			Name:        r.GetString("name"),
			StateName:   r.GetString("stateName"),
			CountryName: r.GetString("countryName"),
			TimeZone:    r.GetString("timezone"),
			Latitude:    r.GetString("latitude"),
			Longitude:   r.GetString("longitude"),
		}
		if dest.Latitude == "" && dest.Longitude == "" && lat != "" && lon != "" {
			dest.Latitude, dest.Longitude = lat, lon
		}
		return dest, nil
	}

	if len(matches) > 1 {
		slices.SortFunc(matches, func(a, b *core.Record) int {
			return cmp.Or(
				cmp.Compare(a.GetString("countryName"), b.GetString("countryName")),
				cmp.Compare(a.GetString("stateName"), b.GetString("stateName")),
				cmp.Compare(a.GetString("name"), b.GetString("name")),
			)
		})
		const maxListed = 10
		choices := make([]string, 0, min(len(matches), maxListed))
		for _, r := range matches[:min(len(matches), maxListed)] {
			parts := []string{r.GetString("name")}
			if st := r.GetString("stateName"); st != "" {
				parts = append(parts, st)
			}
			if cn := r.GetString("countryName"); cn != "" {
				parts = append(parts, cn)
			}
			choices = append(choices, strings.Join(parts, ", "))
		}
		suffix := ""
		if len(matches) > maxListed {
			suffix = fmt.Sprintf(" (and %d more)", len(matches)-maxListed)
		}
		return bt.Destination{}, fmt.Errorf("several places match %q: %s%s. Pass country or state to pick one", name, strings.Join(choices, "; "), suffix)
	}

	return bt.Destination{
		Id:          "create_new_" + security.RandomString(10),
		Name:        name,
		StateName:   state,
		CountryName: country,
		Latitude:    lat,
		Longitude:   lon,
	}, nil
}

func hasDestination(existing []bt.Destination, candidate bt.Destination) bool {
	candName := textmatch.Fold(candidate.Name)
	candCountry := textmatch.Fold(candidate.CountryName)
	for _, d := range existing {
		if candidate.Id != "" && !strings.HasPrefix(candidate.Id, "create_new_") && d.Id == candidate.Id {
			return true
		}
		if textmatch.Fold(d.Name) != candName {
			continue
		}
		existingCountry := textmatch.Fold(d.CountryName)
		if candCountry == "" || existingCountry == "" || candCountry == existingCountry {
			return true
		}
	}
	return false
}

func findDestinationIndex(destinations []bt.Destination, target string) (int, error) {
	if len(destinations) == 0 {
		return -1, errors.New("this trip has no destinations")
	}

	trimmed := strings.TrimSpace(target)
	wanted := textmatch.Fold(trimmed)
	var matches []int
	known := make([]string, 0, len(destinations))
	for i, d := range destinations {
		known = append(known, formatDestination(d))
		if (d.Id != "" && d.Id == trimmed) ||
			wanted == textmatch.Fold(d.Name) ||
			(d.CountryName != "" && wanted == textmatch.Fold(d.Name+", "+d.CountryName)) ||
			(d.StateName != "" && d.CountryName != "" && wanted == textmatch.Fold(d.Name+", "+d.StateName+", "+d.CountryName)) {
			matches = append(matches, i)
		}
	}

	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return -1, fmt.Errorf("%q is not a destination of this trip; it has %s", target, strings.Join(known, ", "))
	default:
		return -1, fmt.Errorf("several destinations on this trip match %q; include the country or state", target)
	}
}

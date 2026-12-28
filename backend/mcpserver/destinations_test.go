package mcpserver_test

import (
	"backend/mcpserver"
	"backend/testutil"
	"reflect"
	"strings"
	"testing"
)

func seedPlaces(t *testing.T, s *testServer) (rondaSpainId, peniscolaId string) {
	t.Helper()
	testutil.CreateRecord(t, s.app, "places", map[string]any{
		"name": "Ronda", "asciiName": "Ronda", "stateCode": "CEB", "stateName": "Cebu",
		"countryCode": "PH", "countryName": "Philippines", "latitude": "9.99910000", "longitude": "123.41220000", "timezone": "Asia/Manila",
	})
	rondaSpain := testutil.CreateRecord(t, s.app, "places", map[string]any{
		"name": "Ronda", "asciiName": "Ronda", "stateCode": "MA", "stateName": "Málaga",
		"countryCode": "ES", "countryName": "Spain", "latitude": "36.74231000", "longitude": "-5.16709000", "timezone": "Europe/Madrid",
	})
	peniscola := testutil.CreateRecord(t, s.app, "places", map[string]any{
		"name": "Peñíscola", "asciiName": "Peniscola", "stateCode": "CS", "stateName": "Castellón",
		"countryCode": "ES", "countryName": "Spain", "latitude": "40.35860000", "longitude": "0.40670000", "timezone": "Europe/Madrid",
	})
	return rondaSpain.Id, peniscola.Id
}

func TestAddDestinationFromPlaces(t *testing.T) {
	s := newWritingServer(t)
	rondaId, peniscolaId := seedPlaces(t, s)

	// Without country or state, ambiguous matches are reported instead of guessing.
	s.expectToolError(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Ronda",
	}, "several places match")

	var out mcpserver.AddDestinationOutput
	s.ok(tokens["collaborator"], "add_destination", map[string]any{
		"tripId": tripId, "name": "ronda", "country": "ES",
	}, &out)

	want := mcpserver.Destination{
		Id: rondaId, Name: "Ronda", StateName: "Málaga", CountryName: "Spain",
		Timezone: "Europe/Madrid", Latitude: "36.74231000", Longitude: "-5.16709000",
	}
	if !reflect.DeepEqual(out.Destination, want) {
		t.Fatalf("unexpected destination %s", pretty(out.Destination))
	}
	if !reflect.DeepEqual(out.Destinations, []string{"Paris, France", "Ronda, Spain"}) {
		t.Fatalf("unexpected destinations %v", out.Destinations)
	}

	// Repeating the call does not add a duplicate.
	s.expectToolError(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Ronda", "country": "Spain",
	}, "already a destination")

	// Accent-insensitive lookup through asciiName.
	out = mcpserver.AddDestinationOutput{}
	s.ok(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Peniscola",
	}, &out)
	if out.Destination.Id != peniscolaId || out.Destination.Name != "Peñíscola" {
		t.Fatalf("expected Peñíscola from places, got %s", pretty(out.Destination))
	}

	var trip struct {
		Destinations []string `json:"destinations"`
	}
	s.ok(tokens["owner"], "get_trip", map[string]any{"tripId": tripId}, &trip)
	if !reflect.DeepEqual(trip.Destinations, []string{"Paris, France", "Ronda, Spain", "Peñíscola, Spain"}) {
		t.Fatalf("get_trip destinations = %v", trip.Destinations)
	}
}

func TestAddDestinationPlacement(t *testing.T) {
	s := newWritingServer(t)

	var out mcpserver.AddDestinationOutput
	s.ok(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Lyon", "country": "France", "before": "Paris",
	}, &out)
	if !reflect.DeepEqual(out.Destinations, []string{"Lyon, France", "Paris, France"}) {
		t.Fatalf("before: got %v", out.Destinations)
	}

	out = mcpserver.AddDestinationOutput{}
	s.ok(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Marseille", "country": "France", "after": "Paris, France",
	}, &out)
	if !reflect.DeepEqual(out.Destinations, []string{"Lyon, France", "Paris, France", "Marseille, France"}) {
		t.Fatalf("after: got %v", out.Destinations)
	}

	out = mcpserver.AddDestinationOutput{}
	s.ok(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Dijon", "country": "France", "position": 2,
	}, &out)
	if !reflect.DeepEqual(out.Destinations, []string{"Lyon, France", "Dijon, France", "Paris, France", "Marseille, France"}) {
		t.Fatalf("position: got %v", out.Destinations)
	}

	// Adding to a trip that has no destinations yet works cleanly.
	out = mcpserver.AddDestinationOutput{}
	s.ok(tokens["owner"], "add_destination", map[string]any{
		"tripId": pastTripId, "name": "Rome", "country": "Italy",
	}, &out)
	if !reflect.DeepEqual(out.Destinations, []string{"Rome, Italy"}) {
		t.Fatalf("empty trip: got %v", out.Destinations)
	}
}

func TestAddDestinationCustomWithCoordinates(t *testing.T) {
	s := newWritingServer(t)

	var out mcpserver.AddDestinationOutput
	s.ok(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Vejer de la Frontera", "state": "Cádiz", "country": "Spain",
		"latitude": 36.252, "longitude": -5.963,
	}, &out)

	if !strings.HasPrefix(out.Destination.Id, "create_new_") ||
		out.Destination.Name != "Vejer de la Frontera" ||
		out.Destination.StateName != "Cádiz" ||
		out.Destination.CountryName != "Spain" ||
		out.Destination.Latitude != "36.252" ||
		out.Destination.Longitude != "-5.963" ||
		out.Destination.Timezone != "Europe/Madrid" {
		t.Fatalf("unexpected custom destination %s", pretty(out.Destination))
	}
}

func TestAddDestinationRefusesWhatDoesNotFit(t *testing.T) {
	s := newWritingServer(t)

	for contains, args := range map[string]map[string]any{
		"name is required":           {"name": "   "},
		"at most one of":             {"name": "Ronda", "after": "Paris", "before": "Paris"},
		"position must be at least":  {"name": "Ronda", "position": -1},
		"out of range":               {"name": "Ronda", "position": 3},
		"not a destination":          {"name": "Ronda", "after": "Tokyo"},
		"must be given together":     {"name": "Ronda", "latitude": 36.74},
		"latitude must be between":   {"name": "Ronda", "latitude": 91, "longitude": 0},
		"longitude must be between":  {"name": "Ronda", "latitude": 0, "longitude": -181},
	} {
		s.expectToolError(tokens["owner"], "add_destination", withTrip(args, tripId), contains)
	}
}

func TestRemoveDestination(t *testing.T) {
	s := newWritingServer(t)
	seedPlaces(t, s)

	s.ok(tokens["owner"], "add_destination", map[string]any{
		"tripId": tripId, "name": "Ronda", "country": "Spain",
	}, nil)

	var out mcpserver.RemoveDestinationOutput
	s.ok(tokens["collaborator"], "remove_destination", map[string]any{
		"tripId": tripId, "destination": "Paris",
	}, &out)
	if out.Removed.Name != "Paris" || !reflect.DeepEqual(out.Destinations, []string{"Ronda, Spain"}) {
		t.Fatalf("unexpected removal %s", pretty(out))
	}

	// Activities and lodgings on the trip are untouched.
	if _, err := s.app.FindRecordById("activities", activityId); err != nil {
		t.Fatalf("activity should remain after removing destination: %v", err)
	}

	// Removing by "Name, Country" empties the list cleanly.
	out = mcpserver.RemoveDestinationOutput{}
	s.ok(tokens["owner"], "remove_destination", map[string]any{
		"tripId": tripId, "destination": "Ronda, Spain",
	}, &out)
	if out.Removed.Name != "Ronda" || len(out.Destinations) != 0 {
		t.Fatalf("expected empty destinations, got %s", pretty(out))
	}

	s.expectToolError(tokens["owner"], "remove_destination", map[string]any{
		"tripId": tripId, "destination": "Ronda",
	}, "no destinations")
	s.expectToolError(tokens["owner"], "remove_destination", map[string]any{
		"tripId": tripId, "destination": "  ",
	}, "destination is required")

	// When two destinations share a name in different countries, removing by name alone asks to disambiguate.
	s.ok(tokens["owner"], "add_destination", map[string]any{"tripId": tripId, "name": "Ronda", "country": "Spain"}, nil)
	s.ok(tokens["owner"], "add_destination", map[string]any{"tripId": tripId, "name": "Ronda", "country": "Philippines"}, nil)
	s.expectToolError(tokens["owner"], "remove_destination", map[string]any{
		"tripId": tripId, "destination": "Ronda",
	}, "several destinations")

	out = mcpserver.RemoveDestinationOutput{}
	s.ok(tokens["owner"], "remove_destination", map[string]any{
		"tripId": tripId, "destination": "Ronda, Philippines",
	}, &out)
	if !reflect.DeepEqual(out.Destinations, []string{"Ronda, Spain"}) {
		t.Fatalf("expected only Ronda, Spain left, got %v", out.Destinations)
	}
}

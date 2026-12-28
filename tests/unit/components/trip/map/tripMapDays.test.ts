import { describe, expect, it } from 'vitest';

import { buildTripMapDays, DAY_COLORS, dayColor, routesForDay } from '@src/components/trip/map/tripMapDays';

import type { LatLng, TripMapMarker, TripMapRoute } from '@src/components/trip/map/tripMapData';
import type { Trip } from '@src/types/trips';

const POS: LatLng = [37.3891, -5.9845];

const aTrip = (
  startDay: string,
  endDay: string,
  extra: Partial<Pick<Trip, 'startDate' | 'endDate' | 'startDay' | 'endDay'>> = {}
) => ({
  startDay: `${startDay}T00:00:00Z`,
  endDay: `${endDay}T00:00:00Z`,
  startDate: `${startDay}T00:00:00`,
  endDate: `${endDay}T23:59:59`,
  ...extra,
});

const aMarker = (id: string, overrides: Partial<TripMapMarker> = {}): TripMapMarker => ({
  id,
  key: `${id}-${overrides.role || 'place'}`,
  entryType: 'activity',
  kind: 'activity',
  name: id,
  role: 'place',
  position: POS,
  ...overrides,
});

describe('dayColor', () => {
  it('assigns distinct colors and wraps after the palette length', () => {
    expect(dayColor(0)).toBe(DAY_COLORS[0]);
    expect(dayColor(1)).toBe(DAY_COLORS[1]);
    expect(dayColor(0)).not.toBe(dayColor(1));
    expect(dayColor(DAY_COLORS.length)).toBe(DAY_COLORS[0]);
  });
});

describe('buildTripMapDays', () => {
  it('orders each day in visit order and assigns a distinct color per day on multi-day trips', () => {
    const markers: TripMapMarker[] = [
      aMarker('dinner', { name: 'Dinner', startTime: '2026-06-01T20:00:00' }),
      aMarker('alcazar', { name: 'Alcazar', startTime: '2026-06-01T09:30:00' }),
      aMarker('cathedral', { name: 'Cathedral', startTime: '2026-06-01T14:00:00' }),
      aMarker('plaza', { name: 'Plaza', startTime: '2026-06-02T11:00:00' }),
      aMarker('tapas', { name: 'Tapas', startTime: '2026-06-02T19:00:00' }),
    ];

    const plan = buildTripMapDays(aTrip('2026-06-01', '2026-06-03'), markers);

    expect(plan.multiDay).toBe(true);
    expect(plan.days.map((d) => [d.date, d.dayNumber, d.markers.length])).toEqual([
      ['2026-06-01', 1, 3],
      ['2026-06-02', 2, 2],
      ['2026-06-03', 3, 0],
    ]);

    expect(plan.days[0].markers.map((m) => [m.order, m.marker.id, m.color])).toEqual([
      [1, 'alcazar', DAY_COLORS[0]],
      [2, 'cathedral', DAY_COLORS[0]],
      [3, 'dinner', DAY_COLORS[0]],
    ]);
    expect(plan.days[1].markers.map((m) => [m.order, m.marker.id, m.color])).toEqual([
      [1, 'plaza', DAY_COLORS[1]],
      [2, 'tapas', DAY_COLORS[1]],
    ]);
    expect(plan.days[0].color).not.toBe(plan.days[1].color);
    expect(plan.byMarkerKey.get('cathedral-place')).toMatchObject({
      order: 2,
      date: '2026-06-01',
      dayNumber: 1,
      color: DAY_COLORS[0],
    });
    expect(plan.byMarkerKey.get('tapas-place')).toMatchObject({
      order: 2,
      date: '2026-06-02',
      dayNumber: 2,
      color: DAY_COLORS[1],
    });
  });

  it('numbers pins without day colors when the trip is a single day', () => {
    const markers: TripMapMarker[] = [
      aMarker('afternoon', { startTime: '2026-06-01T15:00:00' }),
      aMarker('morning', { startTime: '2026-06-01T09:00:00' }),
    ];

    const plan = buildTripMapDays(aTrip('2026-06-01', '2026-06-01'), markers);

    expect(plan.multiDay).toBe(false);
    expect(plan.days).toHaveLength(1);
    expect(plan.days[0].markers.map((m) => [m.order, m.marker.id, m.color])).toEqual([
      [1, 'morning', undefined],
      [2, 'afternoon', undefined],
    ]);
    expect(plan.byMarkerKey.get('morning-place')?.color).toBeUndefined();
    expect(plan.byMarkerKey.get('morning-place')?.order).toBe(1);
  });

  it('places multi-day lodging at check-in, after activities on mid-stay days, and at check-out', () => {
    const markers: TripMapMarker[] = [
      aMarker('hotel', {
        entryType: 'lodging',
        kind: 'hotel',
        name: 'Hotel Alfonso',
        startTime: '2026-06-01T15:00:00',
        endTime: '2026-06-03T11:00:00',
      }),
      aMarker('lunch1', { startTime: '2026-06-01T13:00:00' }),
      aMarker('museum2', { startTime: '2026-06-02T10:00:00' }),
      aMarker('train3', {
        entryType: 'transportation',
        kind: 'train',
        role: 'origin',
        startTime: '2026-06-03T13:00:00',
        endTime: '2026-06-03T15:00:00',
      }),
    ];

    const plan = buildTripMapDays(aTrip('2026-06-01', '2026-06-03'), markers);

    // Day 1: lunch at 13:00, hotel check-in at 15:00
    expect(plan.days[0].markers.map((m) => [m.order, m.marker.id, Boolean(m.midStay)])).toEqual([
      [1, 'lunch1', false],
      [2, 'hotel', false],
    ]);
    // Day 2: museum at 10:00, hotel mid-stay last
    expect(plan.days[1].markers.map((m) => [m.order, m.marker.id, Boolean(m.midStay)])).toEqual([
      [1, 'museum2', false],
      [2, 'hotel', true],
    ]);
    // Day 3: hotel check-out at 11:00, train at 13:00
    expect(plan.days[2].markers.map((m) => [m.order, m.marker.id, Boolean(m.midStay)])).toEqual([
      [1, 'hotel', false],
      [2, 'train3', false],
    ]);

    // In "All days", each pin is assigned once to its primary day with contiguous numbering
    expect(plan.byMarkerKey.get('hotel-place')).toMatchObject({ date: '2026-06-01', order: 2 });
    expect(plan.byMarkerKey.get('train3-origin')).toMatchObject({ date: '2026-06-03', order: 1 });
  });

  it('splits overnight transportation origin and destination onto their respective days', () => {
    const markers: TripMapMarker[] = [
      aMarker('flight', {
        entryType: 'transportation',
        kind: 'flight',
        role: 'origin',
        startTime: '2026-06-01T22:00:00',
        endTime: '2026-06-02T07:00:00',
      }),
      aMarker('flight', {
        entryType: 'transportation',
        kind: 'flight',
        role: 'destination',
        startTime: '2026-06-01T22:00:00',
        endTime: '2026-06-02T07:00:00',
      }),
      aMarker('coffee', { startTime: '2026-06-02T09:00:00' }),
    ];

    const plan = buildTripMapDays(aTrip('2026-06-01', '2026-06-02'), markers);

    expect(plan.days[0].markers.map((m) => [m.order, m.marker.key])).toEqual([[1, 'flight-origin']]);
    expect(plan.days[1].markers.map((m) => [m.order, m.marker.key])).toEqual([
      [1, 'flight-destination'],
      [2, 'coffee-place'],
    ]);
  });

  it('orders origin before destination when a same-day journey has matching timestamps', () => {
    const markers: TripMapMarker[] = [
      aMarker('bus', {
        entryType: 'transportation',
        kind: 'bus',
        role: 'destination',
        startTime: '2026-06-01T10:00:00',
        endTime: '2026-06-01T10:00:00',
      }),
      aMarker('bus', {
        entryType: 'transportation',
        kind: 'bus',
        role: 'origin',
        startTime: '2026-06-01T10:00:00',
        endTime: '2026-06-01T10:00:00',
      }),
    ];

    const plan = buildTripMapDays(aTrip('2026-06-01', '2026-06-01'), markers);
    expect(plan.days[0].markers.map((m) => m.marker.role)).toEqual(['origin', 'destination']);
  });

  it('includes days outside the trip range when an entry happens then and ignores undated markers', () => {
    const markers: TripMapMarker[] = [aMarker('early', { startTime: '2026-05-31T21:00:00' }), aMarker('undated')];

    const plan = buildTripMapDays(aTrip('2026-06-01', '2026-06-02'), markers);

    expect(plan.days.map((d) => [d.date, d.dayNumber])).toEqual([
      ['2026-05-31', undefined],
      ['2026-06-01', 1],
      ['2026-06-02', 2],
    ]);
    expect(plan.days[0].markers.map((m) => m.marker.id)).toEqual(['early']);
    expect(plan.byMarkerKey.has('undated-place')).toBe(false);
  });

  it('falls back to legacy startDate and endDate when startDay and endDay are missing', () => {
    const plan = buildTripMapDays({ startDate: '2026-06-01T00:00:00', endDate: '2026-06-02T23:59:59' }, [
      aMarker('a', { startTime: '2026-06-01 10:00:00.000Z' }),
    ]);
    expect(plan.days.map((d) => d.date)).toEqual(['2026-06-01', '2026-06-02']);
    expect(plan.days[0].markers[0].order).toBe(1);
  });
});

describe('routesForDay', () => {
  it('keeps only routes whose origin and destination both occur on the selected day', () => {
    const sameDayRoute: TripMapRoute = {
      id: 'r1',
      key: 'r1-route',
      entryType: 'transportation',
      kind: 'train',
      name: 'Seville → Cordoba',
      from: POS,
      to: [37.8882, -4.7794],
      startTime: '2026-06-01T09:00:00',
      endTime: '2026-06-01T10:00:00',
    };
    const overnightRoute: TripMapRoute = {
      id: 'r2',
      key: 'r2-route',
      entryType: 'transportation',
      kind: 'flight',
      name: 'JFK → MAD',
      from: [40.6398, -73.7789],
      to: [40.4983, -3.5676],
      startTime: '2026-06-01T22:00:00',
      endTime: '2026-06-02T08:00:00',
    };

    const markers: TripMapMarker[] = [
      aMarker('r1', {
        entryType: 'transportation',
        kind: 'train',
        role: 'origin',
        startTime: sameDayRoute.startTime,
        endTime: sameDayRoute.endTime,
      }),
      aMarker('r1', {
        entryType: 'transportation',
        kind: 'train',
        role: 'destination',
        startTime: sameDayRoute.startTime,
        endTime: sameDayRoute.endTime,
      }),
      aMarker('r2', {
        entryType: 'transportation',
        kind: 'flight',
        role: 'origin',
        startTime: overnightRoute.startTime,
        endTime: overnightRoute.endTime,
      }),
      aMarker('r2', {
        entryType: 'transportation',
        kind: 'flight',
        role: 'destination',
        startTime: overnightRoute.startTime,
        endTime: overnightRoute.endTime,
      }),
    ];

    const plan = buildTripMapDays(aTrip('2026-06-01', '2026-06-02'), markers);
    expect(routesForDay([sameDayRoute, overnightRoute], plan.days[0]).map((r) => r.id)).toEqual(['r1']);
    expect(routesForDay([sameDayRoute, overnightRoute], plan.days[1])).toEqual([]);
  });
});

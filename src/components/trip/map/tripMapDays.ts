import dayjs from 'dayjs';

import { dayString, fromStored } from '@src/lib/localTime.ts';

import type { TripMapMarker, TripMapRoute } from '@src/components/trip/map/tripMapData.ts';
import type { Trip } from '@src/types/trips.ts';

/** Distinct high-contrast colors assigned to days when a trip spans more than one day. */
export const DAY_COLORS = [
  '#228be6', // blue
  '#e8590c', // orange
  '#0ca678', // teal
  '#ae3ec9', // grape
  '#e03131', // red
  '#2f9e44', // green
  '#6741d9', // violet
  '#c2255c', // pink
  '#0c8599', // cyan
  '#b45309', // amber
  '#3b5bdb', // indigo
  '#be185d', // rose
] as const;

const MAX_DAYS = 400;

export const dayColor = (index: number): string => DAY_COLORS[Math.abs(index) % DAY_COLORS.length];

/** One marker placed on a given day, in the order it is visited. */
export type DayMarker = {
  marker: TripMapMarker;
  /** 1-based visit order on this day */
  order: number;
  /** YYYY-MM-DD */
  date: string;
  /** 1-based day number within the trip, or undefined when outside the trip's dates */
  dayNumber?: number;
  /** Color for this day when the map spans multiple days */
  color?: string;
  /** True for intermediate nights of a multi-day lodging stay */
  midStay?: boolean;
};

/** One selectable day on the trip map. */
export type TripMapDay = {
  /** YYYY-MM-DD */
  date: string;
  /** 1-based day number within the trip, or undefined when outside the trip's dates */
  dayNumber?: number;
  /** Color assigned to this day */
  color: string;
  /** Placed markers occurring on this day, sorted in visit order */
  markers: DayMarker[];
};

export type TripMapDayPlan = {
  /** All selectable days in chronological order */
  days: TripMapDay[];
  /** True when the map spans multiple days and pins should be colored by day */
  multiDay: boolean;
  /**
   * For "All days" view: each dated marker's primary day, visit order on that
   * day, and day color (when multiDay).
   */
  byMarkerKey: Map<string, DayMarker>;
};

const tripDayString = (storedDay?: string, legacyDate?: string): string | undefined => {
  if (storedDay) {
    const day = dayString(storedDay);
    if (dayjs(day).isValid()) {
      return day;
    }
  }
  if (legacyDate) {
    const parsed = dayjs(legacyDate);
    if (parsed.isValid()) {
      return parsed.format('YYYY-MM-DD');
    }
  }
  return undefined;
};

type Occurrence = {
  marker: TripMapMarker;
  date: string;
  time: string;
  midStay: boolean;
  /** Whether this occurrence is the marker's primary day for "All days" view */
  primary: boolean;
};

const enumerateDays = (startDay: string, endDay: string): string[] => {
  const start = dayjs(startDay);
  const end = dayjs(endDay);
  if (!start.isValid()) {
    return [];
  }
  if (!end.isValid() || end.isBefore(start, 'day')) {
    return [start.format('YYYY-MM-DD')];
  }
  const result: string[] = [];
  for (let d = start; !d.isAfter(end, 'day') && result.length < MAX_DAYS; d = d.add(1, 'day')) {
    result.push(d.format('YYYY-MM-DD'));
  }
  return result;
};

const occurrencesOf = (marker: TripMapMarker): Occurrence[] => {
  const startWall = fromStored(marker.startTime);
  const endWall = fromStored(marker.endTime);
  const startDay = startWall?.slice(0, 10);
  const endDay = endWall?.slice(0, 10);

  if (marker.entryType === 'transportation') {
    if (marker.role === 'origin') {
      return startDay && startWall ? [{ marker, date: startDay, time: startWall, midStay: false, primary: true }] : [];
    }
    if (marker.role === 'destination') {
      const date = endDay || startDay;
      const time = endWall || startWall;
      return date && time ? [{ marker, date, time, midStay: false, primary: true }] : [];
    }
    // Single-place transportation (rental_car, parking): pick-up / drop-off days
    const list: Occurrence[] = [];
    if (startDay && startWall) {
      list.push({ marker, date: startDay, time: startWall, midStay: false, primary: true });
    }
    if (endDay && endWall && endDay !== startDay) {
      list.push({ marker, date: endDay, time: endWall, midStay: false, primary: !startDay });
    }
    return list;
  }

  if (marker.entryType === 'lodging') {
    if (!startDay || !startWall) {
      return [];
    }
    const span = enumerateDays(startDay, endDay || startDay);
    return span.map((date) => {
      const isStart = date === startDay;
      const isEnd = !!endDay && date === endDay && endDay !== startDay;
      const midStay = !isStart && !isEnd;
      const time = isStart ? startWall : isEnd && endWall ? endWall : `${date}T23:59:59`;
      return { marker, date, time, midStay, primary: isStart };
    });
  }

  // Activity
  return startDay && startWall ? [{ marker, date: startDay, time: startWall, midStay: false, primary: true }] : [];
};

const ROLE_ORDER: Record<TripMapMarker['role'], number> = {
  origin: 0,
  place: 1,
  destination: 2,
};

const compareOccurrences = (a: Occurrence, b: Occurrence): number => {
  if (a.midStay !== b.midStay) {
    return a.midStay ? 1 : -1;
  }
  const timeCmp = a.time.localeCompare(b.time);
  if (timeCmp !== 0) {
    return timeCmp;
  }
  if (a.marker.id === b.marker.id) {
    return ROLE_ORDER[a.marker.role] - ROLE_ORDER[b.marker.role];
  }
  const nameCmp = a.marker.name.localeCompare(b.marker.name);
  if (nameCmp !== 0) {
    return nameCmp;
  }
  return a.marker.key.localeCompare(b.marker.key);
};

/**
 * Organizes a trip's map markers by day in visit order and assigns a distinct
 * color per day when the map spans multiple days.
 */
export const buildTripMapDays = (
  trip: Pick<Trip, 'startDate' | 'endDate' | 'startDay' | 'endDay'>,
  markers: TripMapMarker[]
): TripMapDayPlan => {
  const tripStart = tripDayString(trip.startDay, trip.startDate);
  const tripEnd = tripDayString(trip.endDay, trip.endDate);

  const daySet = new Set<string>();
  if (tripStart && tripEnd) {
    for (const date of enumerateDays(tripStart, tripEnd)) {
      daySet.add(date);
    }
  } else if (tripStart) {
    daySet.add(tripStart);
  }

  const byDate = new Map<string, Occurrence[]>();
  const primaryByDate = new Map<string, Occurrence[]>();

  for (const marker of markers) {
    const occs = occurrencesOf(marker);
    for (const occ of occs) {
      // Mid-stay nights do not invent extra days outside the trip's range
      if (!occ.midStay) {
        daySet.add(occ.date);
      }
      const list = byDate.get(occ.date) || [];
      list.push(occ);
      byDate.set(occ.date, list);

      if (occ.primary) {
        const primaries = primaryByDate.get(occ.date) || [];
        primaries.push(occ);
        primaryByDate.set(occ.date, primaries);
      }
    }
  }

  const sortedDates = [...daySet].sort((a, b) => a.localeCompare(b));
  const multiDay = sortedDates.length > 1;
  const tripStartDayjs = tripStart ? dayjs(tripStart) : undefined;
  const byMarkerKey = new Map<string, DayMarker>();

  const days: TripMapDay[] = sortedDates.map((date, index) => {
    const color = dayColor(index);
    const inTrip = !!tripStart && !!tripEnd && date >= tripStart && date <= tripEnd;
    const dayNumber = inTrip && tripStartDayjs ? dayjs(date).diff(tripStartDayjs, 'day') + 1 : undefined;

    const occs = [...(byDate.get(date) || [])].sort(compareOccurrences);
    const dayMarkers: DayMarker[] = occs.map((occ, orderIndex) => ({
      marker: occ.marker,
      order: orderIndex + 1,
      date,
      dayNumber,
      color: multiDay ? color : undefined,
      midStay: occ.midStay || undefined,
    }));

    const primaries = [...(primaryByDate.get(date) || [])].sort(compareOccurrences);
    primaries.forEach((occ, orderIndex) => {
      byMarkerKey.set(occ.marker.key, {
        marker: occ.marker,
        order: orderIndex + 1,
        date,
        dayNumber,
        color: multiDay ? color : undefined,
      });
    });

    return {
      date,
      dayNumber,
      color,
      markers: dayMarkers,
    };
  });

  return { days, multiDay, byMarkerKey };
};

/** Routes whose origin and destination both occur on the given day. */
export const routesForDay = (routes: TripMapRoute[], day: TripMapDay): TripMapRoute[] => {
  const keys = new Set(day.markers.map((item) => item.marker.key));
  return routes.filter((route) => keys.has(`${route.id}-origin`) && keys.has(`${route.id}-destination`));
};

import { Button, Group, Stack, Text } from '@mantine/core';
import dayjs from 'dayjs';
import { useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { Marker, Polyline } from 'react-leaflet';
import { Link } from 'react-router-dom';

import { useCurrentUser } from '@src/auth/useCurrentUser.ts';
import { buildStopIcon } from '@src/components/maps/markerIcons.ts';
import { MapPopup } from '@src/components/trip/map/MapPopup.tsx';
import { entryLink } from '@src/components/trip/map/tripMapData.ts';
import { routesForDay } from '@src/components/trip/map/tripMapDays.ts';
import { kindLabel, roleLabel } from '@src/components/trip/map/tripMapLabels.ts';
import { ENTRY_COLORS, markerIconFor } from '@src/components/trip/map/tripMarkerIcons.ts';
import { bend, isAtStop } from '@src/components/trip/map/tripStops.ts';
import { useOpenPopup } from '@src/components/trip/map/useOpenPopup.ts';
import { useZoom } from '@src/components/trip/map/useZoom.ts';
import { monthDayFormat } from '@src/lib/dateLanguage.ts';
import { formatDateTime } from '@src/lib/time.ts';

import type { TripMapData, TripMapEntry, TripMapMarker } from '@src/components/trip/map/tripMapData.ts';
import type { DayMarker, TripMapDay, TripMapDayPlan } from '@src/components/trip/map/tripMapDays.ts';
import type { TripStop } from '@src/components/trip/map/tripStops.ts';
import type { Marker as LeafletMarker } from 'leaflet';

/** From this zoom on the map shows a region rather than the trip, and every pin has room */
const CLOSE = 9;

const EntryTime = ({ entry }: { entry: TripMapEntry }) => {
  const { user } = useCurrentUser();
  if (!entry.startTime) {
    return null;
  }
  return (
    <Text size="xs" c="dimmed" component="div">
      {formatDateTime(entry.startTime, user)}
      {entry.endTime && entry.endTime !== entry.startTime ? ` – ${formatDateTime(entry.endTime, user)}` : ''}
    </Text>
  );
};

type PinItem = {
  marker: TripMapMarker;
  order?: number;
  color?: string;
  date?: string;
  dayNumber?: number;
};

/** The trip's pins and journey lines, for use inside a MapContainer. */
export const TripEntryLayers = ({
  tripId,
  data,
  stops,
  dayPlan,
  selectedDay,
  picked,
}: {
  tripId: string;
  data: TripMapData;
  stops: TripStop[];
  dayPlan: TripMapDayPlan;
  /** When set, only this day's pins and routes are shown */
  selectedDay?: TripMapDay;
  /** The pin picked in the list beside the map */
  picked: { key: string } | null;
}) => {
  const { t } = useTranslation();
  const close = useZoom() >= CLOSE;
  const pins = useRef(new Map<string, LeafletMarker>());
  useOpenPopup(pins, picked);

  const visibleRoutes = selectedDay ? routesForDay(data.routes, selectedDay) : data.routes;
  const routeColor = selectedDay && dayPlan.multiDay ? selectedDay.color : ENTRY_COLORS.transportation;

  const visiblePins: PinItem[] = selectedDay
    ? selectedDay.markers
    : data.markers
        // From afar the destination's own pin stands for what is there
        .filter((marker) => close || !isAtStop(stops, marker))
        .map((marker): PinItem => {
          const info: DayMarker | undefined = dayPlan.byMarkerKey.get(marker.key);
          return info || { marker };
        });

  const dayText = (item: PinItem) => {
    if (!dayPlan.multiDay && !selectedDay) {
      return undefined;
    }
    if (item.dayNumber !== undefined) {
      return t('trip_day_n', 'Day {{day}}', { day: item.dayNumber });
    }
    return item.date ? dayjs(item.date).format(monthDayFormat()) : undefined;
  };

  return (
    <>
      {visibleRoutes.map((route) => (
        <Polyline
          key={route.key}
          positions={route.kind === 'flight' ? bend(route.from, route.to) : [route.from, route.to]}
          className="surmai-map-route"
          pathOptions={{
            color: routeColor,
            weight: 3,
            opacity: 0.8,
            dashArray: route.kind === 'flight' ? '6 8' : undefined,
          }}
        />
      ))}

      {visiblePins.map((item) => {
        const { marker, order, color } = item;
        const dayLabel = dayText(item);
        const headerParts = [dayLabel, order !== undefined ? `#${order}` : undefined, kindLabel(t, marker)].filter(
          Boolean
        );
        return (
          <Marker
            key={marker.key}
            position={marker.position}
            icon={markerIconFor(marker, order !== undefined || color ? { order, color } : undefined)}
            title={marker.name}
            // Above the things to do around it, and the picked pin on top of its neighbors
            zIndexOffset={picked?.key === marker.key ? 7000 : 5000}
            ref={(pin) => {
              if (pin) {
                pins.current.set(marker.key, pin);
              } else {
                pins.current.delete(marker.key);
              }
            }}
          >
            <MapPopup>
              <Stack gap={4} miw={200}>
                <Group gap={6} align="center" wrap="nowrap">
                  {color && (
                    <span
                      style={{
                        width: 8,
                        height: 8,
                        borderRadius: '50%',
                        background: color,
                        flexShrink: 0,
                      }}
                      aria-hidden
                    />
                  )}
                  <Text size="xs" c="dimmed" tt="uppercase" fw={700} lts="0.06em" component="div">
                    {headerParts.join(' · ')}
                  </Text>
                </Group>
                <Text fw={600} size="sm" component="div">
                  {marker.name}
                </Text>
                {marker.placeName && marker.placeName !== marker.name && (
                  <Text size="xs" component="div">
                    {roleLabel(t, marker.role) ? `${roleLabel(t, marker.role)}: ` : ''}
                    {marker.placeName}
                  </Text>
                )}
                <EntryTime entry={marker} />
                <Button
                  component={Link}
                  to={entryLink(tripId, marker)}
                  size="compact-xs"
                  variant="light"
                  mt={4}
                  style={{ alignSelf: 'flex-start' }}
                >
                  {t('trip_map_open_entry', 'Open in trip')}
                </Button>
              </Stack>
            </MapPopup>
          </Marker>
        );
      })}
    </>
  );
};

/** The trip's destinations, numbered in their order. Each opens when it is picked. */
export const StopMarkers = ({
  stops,
  open,
  onOpen,
}: {
  stops: TripStop[];
  open?: TripStop;
  onOpen: (stop: TripStop) => void;
}) => {
  const close = useZoom() >= CLOSE;
  return stops
    .filter((stop) => stop.position && !(close && stop === open))
    .map((stop) => (
      <Marker
        key={stop.number}
        position={stop.position!}
        icon={buildStopIcon(stop.number, stop.destination.name)}
        title={stop.destination.name}
        zIndexOffset={8000}
        eventHandlers={{ click: () => onOpen(stop) }}
      />
    ));
};

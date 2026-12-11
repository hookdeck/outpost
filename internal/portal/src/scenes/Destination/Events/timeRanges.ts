export interface TimeRange {
  value: string;
  label: string;
  description: string;
  hours: number | null;
}

export const TIME_RANGES: TimeRange[] = [
  {
    value: "24h",
    label: "Last 24h",
    description: "the last 24 hours",
    hours: 24,
  },
  {
    value: "7d",
    label: "Last 7d",
    description: "the last 7 days",
    hours: 7 * 24,
  },
  {
    value: "30d",
    label: "Last 30d",
    description: "the last 30 days",
    hours: 30 * 24,
  },
  { value: "all", label: "All time", description: "all time", hours: null },
];

export const DEFAULT_TIME_RANGE = TIME_RANGES[0];
export const ALL_TIME_RANGE = TIME_RANGES[TIME_RANGES.length - 1];

import Button from "../../../common/Button/Button";
import { TIME_RANGES, type TimeRange } from "./timeRanges";

interface EventFilterEmptyStateProps {
  timeRange: TimeRange;
  status: string;
  hasTopics: boolean;
  onSelectTimeRange: (timeRange: TimeRange) => void;
}

const STATUS_LABELS: Record<string, string> = {
  success: "successful",
  failed: "failed",
};

const EventFilterEmptyState: React.FC<EventFilterEmptyStateProps> = ({
  timeRange,
  status,
  hasTopics,
  onSelectTimeRange,
}) => {
  const statusLabel = STATUS_LABELS[status];
  const message = [
    "No",
    statusLabel,
    "deliveries for this event",
    hasTopics && "with the selected topics",
    timeRange.hours !== null && `in ${timeRange.description}`,
  ]
    .filter(Boolean)
    .join(" ");

  const widerRanges = TIME_RANGES.filter(
    (range) =>
      timeRange.hours !== null &&
      (range.hours === null || range.hours > timeRange.hours),
  );

  return (
    <div className="destination-attempts__empty-state">
      <span className="body-m muted">{message}.</span>
      {widerRanges.length > 0 && (
        <div className="destination-attempts__empty-state-actions">
          {widerRanges.map((range) => (
            <Button key={range.value} onClick={() => onSelectTimeRange(range)}>
              Search {range.description}
            </Button>
          ))}
        </div>
      )}
    </div>
  );
};

export default EventFilterEmptyState;

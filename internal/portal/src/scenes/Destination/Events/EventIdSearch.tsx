import { useEffect, useRef, useState } from "react";
import SearchInput from "../../../common/SearchInput/SearchInput";

const DEBOUNCE_MS = 300;

interface EventIdSearchProps {
  value: string;
  onChange: (value: string) => void;
}

// Search box for the event_id filter. It keeps its own draft so typing stays
// responsive, and only applies the filter once the user pauses.
const EventIdSearch: React.FC<EventIdSearchProps> = ({ value, onChange }) => {
  const [draft, setDraft] = useState(value);
  const [prevValue, setPrevValue] = useState(value);
  const debounceRef = useRef<ReturnType<typeof setTimeout>>(undefined);

  // Show filter changes made elsewhere, like the details drawer's filter
  // button. Adjusting state during render avoids an extra Effect pass:
  // https://react.dev/learn/you-might-not-need-an-effect#adjusting-some-state-when-a-prop-changes
  if (value !== prevValue) {
    setPrevValue(value);
    setDraft(value);
  }

  // Don't apply a pending filter after the component is gone.
  useEffect(() => () => clearTimeout(debounceRef.current), []);

  const handleChange = (next: string) => {
    setDraft(next);
    clearTimeout(debounceRef.current);

    const trimmed = next.trim();
    if (!trimmed) {
      onChange("");
      return;
    }
    debounceRef.current = setTimeout(() => onChange(trimmed), DEBOUNCE_MS);
  };

  return (
    <SearchInput
      value={draft}
      onChange={handleChange}
      placeholder="Filter by event ID"
    />
  );
};

export default EventIdSearch;

import { useEffect, useRef, useState } from "react";
import SearchInput from "../../../common/SearchInput/SearchInput";

const DEBOUNCE_MS = 300;

interface EventIdSearchProps {
  value: string;
  onChange: (value: string) => void;
}

const EventIdSearch: React.FC<EventIdSearchProps> = ({ value, onChange }) => {
  const [draft, setDraft] = useState(value);
  const [prevValue, setPrevValue] = useState(value);
  const debounceRef = useRef<ReturnType<typeof setTimeout>>(undefined);

  // Pick up filter changes made elsewhere, e.g. the details drawer's button.
  if (value !== prevValue) {
    setPrevValue(value);
    setDraft(value);
  }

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

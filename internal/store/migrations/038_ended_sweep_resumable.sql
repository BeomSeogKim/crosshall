-- A member the owner's sweep of ended sessions (owner depart --ended)
-- departed now counts as departed by its session's clean end, so a resume
-- of that session brings it back. Sweeps whose operation record is still
-- kept (ops are kept for the retention window) are converted; a binding
-- departed again since, or by name, is not.
UPDATE binding SET departed_by_hook = 1, departed_by_owner = 0
WHERE state = 'departed' AND departed_by_owner = 1 AND EXISTS (
    SELECT 1 FROM op, json_each(op.result, '$.data.departed') d
    WHERE op.scope = 'owner:depart-ended' AND op.at_ms = binding.departed_at_ms
      AND json_extract(d.value, '$.binding_id') = binding.id);

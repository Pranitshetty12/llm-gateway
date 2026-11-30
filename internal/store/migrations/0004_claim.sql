-- Identifies which HTTP call currently owns a logical request, so a late
-- cleanup from an earlier call can never close a newer one.
ALTER TABLE requests ADD COLUMN claim uuid;

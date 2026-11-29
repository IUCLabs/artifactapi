ALTER TABLE settings ADD COLUMN IF NOT EXISTS vault_health_transit_probe BOOLEAN;
ALTER TABLE settings ADD COLUMN IF NOT EXISTS vault_health_interval_ms INTEGER CHECK (vault_health_interval_ms BETWEEN 1000 AND 3600000);

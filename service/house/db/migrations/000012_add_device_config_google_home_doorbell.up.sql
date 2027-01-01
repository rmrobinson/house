-- Opt-in flag marking a device as the house's doorbell button, exposed to
-- Google Home as device type DOORBELL rather than a plain sensor. Defaults
-- to 0/not-a-doorbell, including for every existing row.
ALTER TABLE device_config ADD COLUMN google_home_doorbell INTEGER NOT NULL DEFAULT 0;

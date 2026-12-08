-- agent inventory (DESIGN 3.2): what the agent last reported about its host.

ALTER TABLE agents ADD COLUMN inventory JSON NULL, ADD COLUMN inventory_at DATETIME(6) NULL;

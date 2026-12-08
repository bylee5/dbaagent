-- the IP an agent's last heartbeat came from: Prometheus scrapes it (http_sd, DESIGN 9.2).

ALTER TABLE agents ADD COLUMN address VARCHAR(64) NOT NULL DEFAULT '';

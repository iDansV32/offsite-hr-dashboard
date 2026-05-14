.PHONY: db-up db-down db-reset build migrate seed serve scheduler clean m3-posture-check demo-check

db-up:
	docker-compose up -d

db-down:
	docker-compose down

db-reset:
	docker-compose down -v
	docker-compose up -d

build:
	go build -o bin/hr_dashboard_migrate ./cmd/hr_dashboard_migrate
	go build -o bin/hr_dashboard_seed ./cmd/hr_dashboard_seed
	go build -o bin/hr_dashboard_server ./cmd/hr_dashboard_server
	go build -o bin/m3_posture_check ./cmd/m3_posture_check
	go build -o bin/hr_dashboard_fireflies_sync ./cmd/hr_dashboard_fireflies_sync
	go build -o bin/hr_dashboard_scheduler ./cmd/hr_dashboard_scheduler
	go build -o bin/hr_dashboard_demo_check ./cmd/hr_dashboard_demo_check

migrate: build
	./bin/hr_dashboard_migrate

# Seed local-dev fixture data. Idempotent — safe to re-run.
seed: build
	./bin/hr_dashboard_seed

# Start the HTTP server on 127.0.0.1:8090. Requires DEV_AUTH_ENABLED=true
# and HR_ENV != production/prod.
serve: build
	./bin/hr_dashboard_server

# M3.7 — automatic Fireflies sync worker. Runs the existing
# meetings.Sync on a fixed interval (default 15m). Refuses to
# boot without HR_FIREFLIES_API_KEY + APP_DATABASE_URL. Stops
# cleanly on SIGINT/SIGTERM. SINGLE REPLICA PER ENVIRONMENT —
# multi-replica deploys are not supported in v1 (design §9).
# See docs/M3.7-automatic-fireflies-sync-design.md.
scheduler: build
	./bin/hr_dashboard_scheduler

# M3.0 provider-posture CI gate. No-op unless M3_AI_ENABLED=true.
# When the env is set, refuses to pass unless M3_PROVIDER_POSTURE_PATH
# points at a valid, unexpired posture file whose model_id matches
# M3_MODEL_ID. See docs/m3-posture-check.md for the full contract.
m3-posture-check: build
	./bin/m3_posture_check

# M5.1 demo readiness probe. Read-only — prints public URL,
# Google OAuth + SMTP env presence, expected mailer mode,
# whether Madison is seeded + has invite_manager, and the
# schema migration max. NEVER prints secrets. Safe to run
# at any time before / during the demo walk.
# See docs/M5.1-demo-checklist.md.
demo-check: build
	./bin/hr_dashboard_demo_check

clean:
	rm -rf bin/

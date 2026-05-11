.PHONY: db-up db-down db-reset build migrate seed serve clean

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

migrate: build
	./bin/hr_dashboard_migrate

# Seed local-dev fixture data. Idempotent — safe to re-run.
seed: build
	./bin/hr_dashboard_seed

# Start the HTTP server on 127.0.0.1:8090. Requires DEV_AUTH_ENABLED=true
# and HR_ENV != production/prod.
serve: build
	./bin/hr_dashboard_server

clean:
	rm -rf bin/

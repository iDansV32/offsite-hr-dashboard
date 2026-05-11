.PHONY: db-up db-down db-reset build migrate clean

db-up:
	docker-compose up -d

db-down:
	docker-compose down

db-reset:
	docker-compose down -v
	docker-compose up -d

build:
	go build -o bin/hr_dashboard_migrate ./cmd/hr_dashboard_migrate

migrate: build
	./bin/hr_dashboard_migrate

clean:
	rm -rf bin/

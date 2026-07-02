# syntax=docker/dockerfile:1

FROM golang:1.26.4-bookworm AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/hr_dashboard_server ./cmd/hr_dashboard_server
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/hr_dashboard_migrate ./cmd/hr_dashboard_migrate

FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app

COPY --from=build /out/hr_dashboard_server /app/hr_dashboard_server
COPY --from=build /out/hr_dashboard_migrate /app/hr_dashboard_migrate
COPY --from=build /src/migrations /app/migrations

ENV HR_DASHBOARD_ADDR=0.0.0.0:8080
EXPOSE 8080

USER nonroot:nonroot
ENTRYPOINT ["/app/hr_dashboard_server"]

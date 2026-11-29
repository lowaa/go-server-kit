# Built from the repo root (docker-compose-dev.yaml sets the context), as
# the demo is part of the root module.
FROM golang:1.27-bookworm

WORKDIR /srv

COPY go.mod go.sum ./
RUN go mod download

COPY db ./db

RUN go build -o demo-api ./db/cmd/demo-api

CMD ["/srv/demo-api"]

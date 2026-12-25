FROM golang:1.27-alpine AS build
WORKDIR /src
RUN apk add --no-cache git
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/gateway ./cmd/gateway \
 && CGO_ENABLED=0 go build -o /out/agent-worker ./cmd/agent-worker \
 && CGO_ENABLED=0 go build -o /out/retrieval ./cmd/retrieval \
 && CGO_ENABLED=0 go build -o /out/agentctl ./cmd/agentctl

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=build /out/ /app/
EXPOSE 8081 8087 8088

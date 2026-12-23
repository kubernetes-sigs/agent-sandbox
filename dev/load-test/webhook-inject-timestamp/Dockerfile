# Run from the repo root:
# docker build -f dev/load-test/webhook-inject-timestamp/Dockerfile -t us-docker.pkg.dev/<project-id>/<repo-name>/webhook-image:latest .
# docker push us-docker.pkg.dev/<project-id>/<repo-name>/webhook-image:latest

# Build go binary
FROM golang:1.27.4 AS builder

WORKDIR /workspace

# Download dependencies first to take advantage of Docker layer caching
COPY go.mod go.sum ./
RUN go mod download

# Copy the source code
COPY dev/load-test/webhook-inject-timestamp/main.go ./dev/load-test/webhook-inject-timestamp/

# Build the binary
RUN CGO_ENABLED=0 GOOS=linux go build -o /webhook ./dev/load-test/webhook-inject-timestamp

# Use a minimal base image
FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=builder /webhook /webhook

ENTRYPOINT ["/webhook"]

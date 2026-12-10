# Builds the frontend, tests and compiles the server, and ships a minimal image.
FROM node:24-alpine AS frontend
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY tsconfig.json webpack.config.js ./
COPY client/ client/
COPY html/ html/
ARG VERSION=upphandling24
RUN VERSION="$VERSION" npx webpack

FROM golang:alpine AS build
ARG VERSION=upphandling24
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY server/ server/
COPY html/all-licenses.txt html/
COPY --from=frontend /app/dist/frontend dist/frontend
RUN apk add --no-cache build-base && go vet ./... && CGO_ENABLED=1 go test -race -timeout 120s ./...
RUN CGO_ENABLED=0 go build -ldflags="-s -w -X main.Version=${VERSION}" -o webtimer .
RUN mkdir /data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /app/webtimer /webtimer
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
EXPOSE 8000
ENTRYPOINT ["/webtimer", "--state", "/data/state.json"]

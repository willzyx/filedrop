FROM golang:1.26-alpine AS build
ENV CGO_ENABLED=0
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/filedrop .

FROM build AS test
# /tmp on tmpfs: the image's overlayfs has no unnamed temporary files, and the
# tests of that mode would be skipped.
RUN --mount=type=tmpfs,target=/tmp go vet ./... && go test ./...

FROM scratch
COPY --from=build /out/filedrop /filedrop

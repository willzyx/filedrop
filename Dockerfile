FROM golang:1.26-alpine AS build
ENV CGO_ENABLED=0
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/filedrop .

FROM build AS test
RUN go vet ./... && go test ./...

FROM scratch
COPY --from=build /out/filedrop /filedrop

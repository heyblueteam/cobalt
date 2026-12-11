FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod main.go identity.txt ready.txt ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/router-app .

FROM alpine:3.22
COPY --from=build /out/router-app /usr/local/bin/router-app
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/router-app"]

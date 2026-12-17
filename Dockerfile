FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /agentgateway .

FROM alpine:3.22
RUN adduser -D -u 10001 gateway && mkdir /data && chown gateway /data
COPY --from=build /agentgateway /usr/local/bin/agentgateway
USER gateway
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["agentgateway"]

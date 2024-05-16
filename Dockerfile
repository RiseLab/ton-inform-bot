FROM golang:1.22-alpine

WORKDIR /app

COPY go.* ./
RUN go mod download && go mod verify

COPY main.go ./
RUN mkdir render

RUN go build -o start

ENTRYPOINT ["./start"]

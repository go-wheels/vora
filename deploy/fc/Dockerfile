FROM golang:1.27.5-bookworm AS go-builder
WORKDIR /src
COPY go.mod go.sum ./
COPY internal/protocol ./internal/protocol
COPY internal/worker ./internal/worker
COPY cmd/vora-fc ./cmd/vora-fc
ENV CGO_ENABLED=0
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /vora-fc ./cmd/vora-fc \
 && go test -mod=readonly -c -o /worker.test ./internal/worker

FROM debian:bookworm-slim AS media-builder
ARG FFMPEG_VERSION=8.0.4
WORKDIR /build
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl gpg gpg-agent make gcc libc6-dev pkg-config nasm xz-utils libx264-dev
RUN curl -fsSLO https://ffmpeg.org/ffmpeg-devel.asc \
 && gpg --batch --import ffmpeg-devel.asc \
 && curl -fsSLO https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz \
 && curl -fsSLO https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz.asc \
 && gpg --batch --status-fd 1 --verify ffmpeg-${FFMPEG_VERSION}.tar.xz.asc ffmpeg-${FFMPEG_VERSION}.tar.xz > verified \
 && grep -F 'VALIDSIG FCF986EA15E6E293A5644F10B4322F04D67658D8 ' verified \
 && tar -xJf ffmpeg-${FFMPEG_VERSION}.tar.xz --strip-components=1
RUN ./configure --disable-doc --disable-debug --disable-ffplay --disable-autodetect \
    --enable-gpl --enable-libx264 --disable-protocols --enable-protocol=file,http,tcp,pipe \
    --disable-demuxers --enable-demuxer=mov,matroska,avi,flv,mpegts,mpegps,ogg,asf,mp3,wav,flac,aac \
 && make -j4 ffmpeg ffprobe

FROM debian:bookworm-slim AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libx264-164 \
 && rm -rf /var/lib/apt/lists/*
COPY --from=media-builder /build/ffmpeg /build/ffprobe /usr/local/bin/
USER 65534:65534
RUN --mount=type=bind,from=go-builder,source=/worker.test,target=/worker.test /worker.test -test.v
COPY --from=go-builder /vora-fc /usr/local/bin/
EXPOSE 9000
ENTRYPOINT ["/usr/local/bin/vora-fc"]

# Copyright (c) 2024 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

ARG base_image
ARG debug_image

ARG SVC=remote-storage

FROM $base_image AS release
ARG TARGETARCH
ARG USER_UID=10001
ARG USER_GID=10001
COPY remote-storage-linux-$TARGETARCH /go/bin/remote-storage-linux
EXPOSE 16686/tcp
ENTRYPOINT ["/go/bin/remote-storage-linux"]
USER ${USER_UID}:${USER_GID}

FROM $debug_image AS debug
ARG TARGETARCH=amd64
ARG USER_UID=10001
ARG USER_GID=10001
COPY remote-storage-debug-linux-$TARGETARCH /go/bin/remote-storage-linux
EXPOSE 16686/tcp
# Delve's API has no authentication, so it must not listen by default.
# Attach explicitly from inside the container with /go/bin/dlv attach.
ENTRYPOINT ["/go/bin/remote-storage-linux"]
USER ${USER_UID}:${USER_GID}

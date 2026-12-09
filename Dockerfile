FROM mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0 AS gobuild-base
RUN tdnf check-update \
    && tdnf install -y \
        git \
        make \
    && tdnf clean all

FROM gobuild-base AS acr-cli
WORKDIR /go/src/github.com/Azure/acr-cli
COPY . .
ARG ACR_VERSION=""
ARG ACR_REVISION=""
RUN make binaries VERSION="$ACR_VERSION" GITCOMMIT="$ACR_REVISION" \
    && mv bin/acr /usr/bin/acr

FROM mcr.microsoft.com/azurelinux/base/core:3.0
RUN tdnf check-update \
    && tdnf --refresh install -y \
        ca-certificates-microsoft \
    && tdnf clean all
COPY --from=acr-cli /usr/bin/acr /usr/bin/acr
ENTRYPOINT [ "/usr/bin/acr" ]

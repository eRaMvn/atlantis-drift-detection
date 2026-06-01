FROM public.ecr.aws/docker/library/golang:1.24.5 AS build

WORKDIR /app

COPY go.mod .
COPY go.sum .
RUN go mod download
COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -a -tags netgo -ldflags '-w' -o /atlantis-drift-detection ./cmd/atlantis-drift-detection/main.go

FROM public.ecr.aws/docker/library/ubuntu:24.04

# git: the app shells out to `git` to clone the target repo (and Terraform uses
#   it for git-sourced modules).
# ca-certificates: HTTPS to Atlantis / GitHub, and for tenv to fetch Terraform.
# curl: download tenv at build time.
RUN apt-get update \
  && apt-get install -y --no-install-recommends ca-certificates curl git \
  && rm -rf /var/lib/apt/lists/*

# tenv (https://github.com/tofuutils/tenv) is a Terraform/OpenTofu version
# manager. We pin and checksum-verify tenv itself for reproducible builds, but
# we deliberately do NOT pin Terraform: at runtime the `terraform` proxy
# resolves the version each project needs (from its required_version
# constraint, a .terraform-version file, or .tool-versions) and installs it on
# demand. This keeps the image from being tied to one Terraform version.
ARG TENV_VERSION=v4.12.2
ARG TENV_SHA256=5ac2aa654d23629a477db864bd73b087500da5bb8625aa14704674a3fbcba969
RUN curl -fsSL -o /tmp/tenv.tar.gz "https://github.com/tofuutils/tenv/releases/download/${TENV_VERSION}/tenv_${TENV_VERSION}_Linux_x86_64.tar.gz" \
  && echo "${TENV_SHA256}  /tmp/tenv.tar.gz" | sha256sum -c - \
  && tar -xzf /tmp/tenv.tar.gz -C /usr/local/bin tenv terraform tofu \
  && chmod +x /usr/local/bin/tenv /usr/local/bin/terraform /usr/local/bin/tofu \
  && rm /tmp/tenv.tar.gz

# Resolve + install the required Terraform version on first use, into a baked,
# writable root that is shared across a single run.
ENV TENV_AUTO_INSTALL=true
ENV TENV_ROOT=/opt/tenv
RUN mkdir -p /opt/tenv

COPY --from=build /atlantis-drift-detection /atlantis-drift-detection

ENTRYPOINT ["/atlantis-drift-detection"]

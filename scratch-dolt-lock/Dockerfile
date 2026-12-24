FROM ubuntu:24.04
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends tini tmux git jq procps util-linux lsof python3 ca-certificates iproute2 curl >/dev/null
RUN useradd -m -u 1001 agent && mkdir -m 1777 /work
COPY dolt bd /usr/local/bin/
COPY gc-base gc-head gc.test /opt/
COPY start.sh road.sh tests.sh second.py /s/

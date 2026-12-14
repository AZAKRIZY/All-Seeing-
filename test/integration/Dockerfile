# Test box: Ubuntu + sshd, with the agent installed by the real install.sh.
# systemd doesn't run in a container, so systemctl is a stub and entrypoint.sh
# starts the agent the way the unit would (same user, groups, credential).
FROM ubuntu:24.04
RUN apt-get update \
 && apt-get install -y --no-install-recommends openssh-server \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /run/sshd && ssh-keygen -A \
 && groupadd docker \
 && printf '#!/bin/sh\necho "[stub] systemctl $*"\n' > /usr/local/bin/systemctl \
 && chmod +x /usr/local/bin/systemctl
COPY bundle/ /opt/allseeing/
RUN /opt/allseeing/install.sh
COPY entrypoint.sh /entrypoint.sh
CMD ["/entrypoint.sh"]

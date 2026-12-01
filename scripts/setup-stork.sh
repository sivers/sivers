#!/bin/sh
if [[ $(id -u) -ne 0 || $(uname) != "OpenBSD" || $(uname -r) != "8.0" ]]; then
    echo "must be run as root on OpenBSD 8.0"
    exit 1
fi
# same for all:
useradd -L daemon -c "stork daemon" -d /var/empty -g =uid -s /sbin/nologin _stork
touch /var/log/stork.log
chown root:wheel /var/log/stork.log
chmod 0640 /var/log/stork.log
rcctl restart syslogd


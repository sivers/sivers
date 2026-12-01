#!/bin/sh
if [[ $(id -u) -ne 0 || $(uname) != "OpenBSD" || $(uname -r) != "8.0" ]]; then
    echo "must be run as root on OpenBSD 8.0"
    exit 1
fi
# same for all:
useradd -L daemon -c "me daemon" -d /var/empty -g =uid -s /sbin/nologin _me
touch /var/log/me.log
chown root:wheel /var/log/me.log
chmod 0640 /var/log/me.log
rcctl restart syslogd


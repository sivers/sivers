#!/bin/sh
if [[ $(id -u) -ne 0 || $(uname) != "OpenBSD" || $(uname -r) != "8.0" ]]; then
    echo "must be run as root on OpenBSD 8.0"
    exit 1
fi
# same for all:
useradd -L daemon -c "nnn daemon" -d /var/empty -g =uid -s /sbin/nologin _nnn
touch /var/log/nnn.log
chown root:wheel /var/log/nnn.log
chmod 0640 /var/log/nnn.log
rcctl restart syslogd
# unique to nnn? none!

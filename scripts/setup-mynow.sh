#!/bin/sh
if [[ $(id -u) -ne 0 || $(uname) != "OpenBSD" || $(uname -r) != "8.0" ]]; then
    echo "must be run as root on OpenBSD 8.0"
    exit 1
fi
# same for all:
useradd -L daemon -c "mynow daemon" -d /var/empty -g =uid -s /sbin/nologin _mynow
touch /var/log/mynow.log
chown root:wheel /var/log/mynow.log
chmod 0640 /var/log/mynow.log
rcctl restart syslogd
# unique to mynow:
chmod o+x /var/www /var/www/html /var/www/html/nownownow.com
mkdir -p /var/www/html/nownownow.com/m
chown -R _mynow:_mynow /var/www/html/nownownow.com/m
chmod -R u+rwX,go+rX,go-w /var/www/html/nownownow.com/m


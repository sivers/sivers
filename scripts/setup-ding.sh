#!/bin/sh
if [[ $(id -u) -ne 0 || $(uname) != "OpenBSD" || $(uname -r) != "8.0" ]]; then
    echo "must be run as root on OpenBSD 8.0"
    exit 1
fi
# same for all:
useradd -L daemon -c "ding daemon" -d /var/empty -g =uid -s /sbin/nologin _ding
touch /var/log/ding.log
chown root:wheel /var/log/ding.log
chmod 0640 /var/log/ding.log
rcctl restart syslogd
# unique to ding:
chown root:_ding /etc/ssl/fed_private.pem
chmod 0440 /etc/ssl/fed_private.pem
chown -R _ding:_ding /var/telegram
chmod -R u+rwX,go= /var/telegram
mkdir -p /var/www/html/sive.rs/book /var/www/html/sive.rs/met
chown -R _ding:_ding /var/www/html/sive.rs
chmod -R u+rwX,go+rX,go-w /var/www/html/sive.rs
touch /var/www/html/nownownow.com/feed.xml
chown _ding:_ding /var/www/html/nownownow.com/feed.xml
chmod 0644 /var/www/html/nownownow.com/feed.xml
chmod o+x /var/www /var/www/html /var/www/html/nownownow.com /var/www/code /var/www/code/b /var/www/code/b/public
chmod -R a+rX,go-w /var/www/code/b/public/sive.rs


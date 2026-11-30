#!/bin/sh
if [[ $(id -u) -ne 0 || $(uname) != "OpenBSD" || $(uname -r) != "8.0" ]]; then
    echo "must be run as root on OpenBSD 8.0"
    exit 1
fi
cp /etc/syslog.conf /etc/syslog.conf.bak
{
    cat <<'EOF'
!!ding
*.*                            /var/log/ding.log
!!me
*.*                            /var/log/me.log
!!mynow
*.*                            /var/log/mynow.log
!!nnn
*.*                            /var/log/nnn.log
!!stork
*.*                            /var/log/stork.log
!*

EOF
    cat /etc/syslog.conf.bak
} > /etc/syslog.conf

rcctl restart syslogd


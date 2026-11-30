#!/bin/ksh
# ./go.sh on live server to compile binaries, move into place, and start

set -A list ding me mynow nnn stork

for i in ${list[@]}; do
	cd $i
	go build
	doas mv -f $i /usr/local/bin/
	cd ..
	doas chown root:bin /usr/local/bin/$i
	doas chmod 0755 /usr/local/bin/$i
	doas install -o root -g wheel -m 0555 rc.d/$i /etc/rc.d/$i
	doas rcctl enable $i
	doas rcctl restart $i
done


#!/bin/sh
set -e
setcap cap_bpf,cap_net_admin+ep /usr/bin/ssho

#!/bin/sh
echo "ran $GITEA_API_URL $GITEA_ADMIN_TOKEN $K8S_NAMESPACE $*"
case "$*" in *broken*) exit 3 ;; esac

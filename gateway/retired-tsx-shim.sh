#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in
    --tsconfig|--import|-r) shift 2 ;;
    --tsconfig=*|--import=*|--no-warnings) shift ;;
    --) shift; break ;;
    -*) echo "retired tsx shim: unsupported flag $1" >&2; exit 1 ;;
    *) break ;;
  esac
done
if [ $# -eq 0 ]; then
  echo "retired tsx shim: target script required" >&2
  exit 1
fi
exec "$@"

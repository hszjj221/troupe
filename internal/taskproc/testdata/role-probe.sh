set -eu
case "$1" in
  write)
    : > allowed
    if (printf unexpected > "$2") 2>/dev/null; then exit 11; fi
    if (printf unexpected > link) 2>/dev/null; then exit 12; fi
    if /bin/sh -c 'printf unexpected > "$1"' sh "$2" 2>/dev/null; then exit 13; fi
    ;;
  wait)
    /bin/sh -c 'trap "" TERM; exec /bin/sleep 120' &
    : > ready
    wait
    ;;
esac

#!/bin/sh
# Print the disk usage of an arkos data directory: one line per top-level entry, then a total.
# Meant to run inside a throwaway container that has the data volume mounted read-only:
#   docker run --rm -v <volume>:/data:ro -v <this file>:/u.sh:ro busybox sh /u.sh /data
# Lines: "DIR <bytes> <files> <name>", "VOL <files> <bytes>" (all *.vol files), "TOTAL <bytes> <files>".
# NOTE: keep this file ASCII only with LF line endings.
dir=${1:-/data}
for d in "$dir"/* "$dir"/.[!.]*; do
  [ -e "$d" ] || continue
  echo "DIR $(du -sb "$d" | cut -f1) $(find "$d" -type f | wc -l) ${d##*/}"
done
echo "VOL $(find "$dir" -type f -name '*.vol' -exec stat -c %s {} + | awk '{ n++; s += $1 } END { print n + 0, s + 0 }')"
echo "TOTAL $(du -sb "$dir" | cut -f1) $(find "$dir" -type f | wc -l)"

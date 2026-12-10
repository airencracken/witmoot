#!/bin/sh
# Print one shard of a list of mutation tables, one per line.
# Usage: scripts/mutation-shard.sh I/N TABLE...
#
# Shard I/N holds the tables whose position, counted from 0, leaves
# remainder I when divided by N. Shards 0/N to N-1/N together hold every
# table exactly once, so parallel CI jobs can each run one shard. A shard
# with no tables is an error: it means N is larger than the list.

shard=$1
shift
bad_shard() {
	echo "shard must be I/N with 0 <= I < N, got: $shard" >&2
	exit 2
}
case $shard in
	*/*) ;;
	*) bad_shard ;;
esac
index=${shard%%/*}
count=${shard#*/}
# Plain decimal numbers of at most two digits, without leading zeros.
for number in "$index" "$count"; do
	case $number in
		'' | *[!0123456789]* | 0?* | ???*) bad_shard ;;
	esac
done
if [ "$index" -ge "$count" ]; then
	bad_shard
fi
position=0
printed=0
for table in "$@"; do
	if [ $((position % count)) -eq "$index" ]; then
		printf '%s\n' "$table" || exit 1
		printed=$((printed + 1))
	fi
	position=$((position + 1))
done
if [ "$printed" -eq 0 ]; then
	echo "shard $shard of $# tables is empty" >&2
	exit 1
fi

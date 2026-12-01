#!/usr/bin/env bash
set -euo pipefail

export LC_ALL=C

die() {
    printf 'Error: %s\n' "$*" >&2
    exit 1
}

run() {
    printf '+' >&2
    printf ' %q' "$@" >&2
    printf '\n' >&2
    "$@"
}

if (( $# < 1 || $# > 3 )); then
    printf 'Usage: %s INPUT [OUTPUT_DIRECTORY [START_SECONDS]]\n' "$0" >&2
    exit 2
fi

input=$1
start=${3:-45}
[[ $start =~ ^[0-9]+$ ]] || die 'Start time must be a nonnegative number of seconds'
[[ -f $input && -r $input ]] || die "Expected a readable local file: $input"
[[ $input = /* ]] || input=$PWD/$input
for tool in ffmpeg ffprobe; do
    command -v "$tool" >/dev/null || die "$tool is required"
done

if (( $# >= 2 )); then
    output=$2
else
    project_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)
    # Linked checkouts also live one level deeper under code.worktrees/.
    if [[ ${project_dir##*/} == code.worktrees ]]; then
        project_dir=${project_dir%/*}
    fi
    output=$project_dir/자료/hls/bbb/v1/720p
fi
[[ -n $output ]] || die 'Output directory is empty'
[[ $output = /* ]] || output=$PWD/$output
output_name=$(basename -- "$output")
case $output_name in
    /|.|..) die "Expected a new output directory: $output" ;;
esac
output_parent=$(dirname -- "$output")
mkdir -p -- "$output_parent"
output_parent=$(cd -- "$output_parent" && pwd -P)
output=$output_parent/$output_name
[[ ! -e $output && ! -L $output ]] || die "Output already exists: $output"

stage=$(mktemp -d "$output_parent/.prepare-media.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
media=$stage/$output_name
mkdir -- "$media"

printf 'Preparing a 60-second clip from %s starting at %ss for %s\n' "$input" "$start" "$output"
ffmpeg -version | sed -n '1p'
ffprobe -version | sed -n '1p'

(
    run cd -- "$media"
    run ffmpeg -hide_banner -nostdin -n -nostats -protocol_whitelist file \
        -ss "$start" -i "$input" -t 60 -map 0:V:0 -map 0:a:0 \
        -vf 'fps=24,scale=1280:720:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=1280:720:(ow-iw)/2:(oh-ih)/2,setsar=1' \
        -c:v libx264 -pix_fmt yuv420p -b:v 3M -maxrate 3300k -bufsize 6M \
        -g 48 -sc_threshold 0 -flags +cgop \
        -c:a aac -profile:a aac_low -b:a 96k \
        -f hls -hls_playlist_type vod -hls_segment_type fmp4 -hls_time 2 \
        -hls_flags independent_segments -start_number 0 \
        -hls_fmp4_init_filename init.mp4 -hls_segment_filename 'segment-%03d.m4s' \
        index.m3u8

    [[ -s init.mp4 ]] || die 'Missing initialization file'
    awk '
        $0 == "#EXTM3U" && NR == 1 { header = 1 }
        $0 == "#EXT-X-PLAYLIST-TYPE:VOD" { vod = 1 }
        $0 == "#EXT-X-TARGETDURATION:2" { target = 1 }
        $0 == "#EXT-X-MEDIA-SEQUENCE:0" { sequence = 1 }
        $0 == "#EXT-X-INDEPENDENT-SEGMENTS" { independent = 1 }
        $0 == "#EXT-X-MAP:URI=\"init.mp4\"" { init = 1 }
        $0 == "#EXT-X-ENDLIST" { endlist = 1 }
        /^#EXTINF:/ {
            if (duration || $0 !~ /^#EXTINF:2(\.0+)?,/) exit 1
            duration = 1
        }
        /^[^#[:space:]]/ {
            if (!duration || endlist || $0 != sprintf("segment-%03d.m4s", count)) exit 1
            duration = 0
            count++
        }
        END {
            if (!(header && vod && target && sequence && independent && init && endlist &&
                  count == 30 && !duration)) exit 1
        }
    ' index.m3u8 || die 'Expected a 60-second VOD playlist with thirty 2-second segments numbered 0–29'

    probe=$(run ffprobe -v error -protocol_whitelist file \
        -show_entries 'stream=codec_name,profile,width,height,r_frame_rate:format=duration' \
        -of compact=p=0 index.m3u8)
    printf '%s\n' "$probe"
    awk -F '[|=]' '
        {
            for (i = 1; i < NF; i += 2) field[$i] = $(i + 1)
            if (field["codec_name"] == "h264" && field["width"] == 1280 &&
                field["height"] == 720 && field["r_frame_rate"] == "24/1") video = 1
            if (field["codec_name"] == "aac" && field["profile"] == "LC") audio = 1
            if (field["duration"] == 60) duration = 1
            for (key in field) delete field[key]
        }
        END { if (!(video && audio && duration)) exit 1 }
    ' <<< "$probe" || die 'Expected 720p24 H.264, AAC-LC, and a 60-second duration'

    for (( index = 0; index < 30; index++ )); do
        printf -v segment 'segment-%03d.m4s' "$index"
        [[ -s $segment ]] || die "Missing media segment: $segment"
        if ! cat init.mp4 "$segment" | ffprobe -v error -f mov -select_streams v:0 \
            -show_entries packet=flags -of csv=p=0 -i pipe:0 | awk '
                NR == 1 && $0 !~ /^K/ { exit 1 }
                END { if (NR != 48) exit 1 }
            '; then
            die "Expected 48 video packets starting with a keyframe in $segment"
        fi
    done
    printf 'Verified 30 two-second segments and a starting video keyframe in each.\n'
)

# The parent is the move target so an existing output directory cannot receive the staged files.
[[ ! -e $output && ! -L $output ]] || die "Output already exists: $output"
run mv -n -- "$media" "$output_parent/"
[[ ! -e $media && -s $output/index.m3u8 ]] || die "Could not publish output: $output"
printf 'Published %s\n' "$output/index.m3u8"

"""Read or merge M4A and Ogg metadata with Mutagen, without decoding audio."""

import base64
import io
import json
import shutil
import sys

from mutagen import File, MutagenError
from mutagen.flac import Picture
from mutagen.mp4 import MP4, MP4Cover, MP4FreeForm
from mutagen.ogg import OggFileType
from PIL import Image


# Editable fields and their MP4 and Vorbis names. Unknown tags remain intact.
FIELDS = {
    "Title": ("©nam", "TITLE"),
    "Artist": ("©ART", "ARTIST"),
    "Album": ("©alb", "ALBUM"),
    "AlbumArtist": ("aART", "ALBUMARTIST"),
    "TrackNumber": ("trkn", "TRACKNUMBER"),
    "DiscNumber": ("disk", "DISCNUMBER"),
    "Year": ("©day", "DATE"),
    "Genre": ("©gen", "GENRE"),
    "Lyrics": ("©lyr", "LYRICS"),
    "Composer": ("©wrt", "COMPOSER"),
    "Label": ("----:com.apple.iTunes:LABEL", "LABEL"),
    "Comment": ("©cmt", "COMMENT"),
    "Translation": ("----:com.apple.iTunes:LYRICS_TRANSLATED", "LYRICS_TRANSLATED"),
}


def first_text(values):
    if not values:
        return ""
    value = values[0]
    return value.decode("utf-8", "replace") if isinstance(value, bytes) else str(value)


def tag_number(values):
    if not values:
        return 0
    value = values[0]
    if isinstance(value, tuple):
        return value[0]
    part = str(value).partition("/")[0]
    return int(part) if part.isdecimal() else 0


def merge_fields(tags, mp4, data):
    cleared = set(data.get("ClearFields") or [])
    view = {}
    for field, keys in FIELDS.items():
        key = keys[0] if mp4 else keys[1]
        # FFmpeg writes an Ogg comment into DESCRIPTION.
        if not mp4 and field == "Comment" and key not in tags and "DESCRIPTION" in tags:
            key = "DESCRIPTION"
        name = field[:1].lower() + field[1:]
        current = tags.get(key, [])
        value = first_text(current)
        if field in ("TrackNumber", "DiscNumber"):
            value = tag_number(current)
        elif field == "Year":
            value = int(value[:4]) if value[:4].isdecimal() else 0
        elif field in ("Artist", "AlbumArtist"):
            value = " / ".join(current)
        view[name] = value

        if name in cleared:
            if key in tags:
                del tags[key]
            continue
        new = data.get(field)
        if field == "Year":
            new = data.get("Date") or (new if new != value else None)
        if not new or new == value or (current and data.get(field + "Fallback")):
            continue
        if mp4 and field in ("TrackNumber", "DiscNumber"):
            tags[key] = [(int(new), current[0][1] if current else 0)]
        elif mp4 and key.startswith("----:"):
            tags[key] = [MP4FreeForm(str(new).encode("utf-8"))]
        else:
            tags[key] = [str(new)]
    return view


def set_cover(tags, mp4, data):
    with Image.open(io.BytesIO(data)) as image:
        width, height = image.size
        mime = Image.MIME.get(image.format)
        if mp4 and mime not in ("image/jpeg", "image/png"):
            buf = io.BytesIO()
            image.convert("RGB").save(buf, format="PNG")
            data, mime = buf.getvalue(), "image/png"
    if mp4:
        fmt = MP4Cover.FORMAT_JPEG if mime == "image/jpeg" else MP4Cover.FORMAT_PNG
        tags["covr"] = [MP4Cover(data, imageformat=fmt)]
        return
    picture = Picture()
    picture.type, picture.mime, picture.data = 3, mime, data
    picture.width, picture.height = width, height
    # Keep booklet and back-cover pictures while making the new front cover first.
    others = []
    for existing in tags.get("metadata_block_picture", []):
        try:
            if Picture(base64.b64decode(existing)).type in (0, 3):
                continue
        except (ValueError, TypeError, MutagenError):
            pass
        others.append(existing)
    tags["metadata_block_picture"] = [base64.b64encode(picture.write()).decode("ascii")] + others
    for key in ("coverart", "coverartmime"):
        if key in tags:
            del tags[key]


def main():
    action, path = sys.argv[1:3]
    data = {}
    if action == "write":
        data = json.load(sys.stdin.buffer)
        path = shutil.copy2(path, sys.argv[3])
    audio = File(path)
    if not isinstance(audio, (MP4, OggFileType)):
        raise ValueError("unsupported audio container")
    if audio.tags is None:
        audio.add_tags()
    mp4 = isinstance(audio, MP4)
    view = merge_fields(audio.tags, mp4, data)
    if action == "read":
        print(json.dumps(view))
        return
    if data.get("CoverData"):
        set_cover(audio.tags, mp4, base64.b64decode(data["CoverData"]))
    audio.save()


if __name__ == "__main__":
    main()

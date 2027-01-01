# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Turn lossy media into lossless files

Nothing that was downloaded is changed or deleted here. Every result is
compared with its source, and is only used if nothing was lost:

    images      decoded once and written as .png, or as lossless .webp if
                they are animated. All pixels are compared.
    videos      their streams are copied into an .mkv as they are, bit for
                bit. In "full" mode the picture is stored as FFV1 instead.
    animations  the frames of a Pixiv animation become one .mkv, unchanged
"""

import os
import re
import sys
import json
import zipfile
import tempfile
import threading
import subprocess
from concurrent.futures import ThreadPoolExecutor

# video codecs that lose nothing
LOSSLESS = {"ffv1", "huffyuv", "ffvhuff", "utvideo", "rawvideo", "png",
            "qtrle", "magicyuv", "lagarith", "v210", "r210", "flashsv"}


class Keep(Exception):
    """The file stays as it is. The text says why, unless it is lossless"""


def webp_chunks(fp, end):
    while fp.tell() + 8 <= end:
        name = fp.read(4)
        size = int.from_bytes(fp.read(4), "little")
        start = fp.tell()
        if name == b"ANMF":
            fp.seek(16, 1)
            yield name
            yield from webp_chunks(fp, min(end, start + size))
        else:
            yield name
        fp.seek(start + size + (size & 1))


def sniff(path):
    """What a file is, going by its contents"""
    ext = os.path.splitext(path)[1].lower()
    with open(path, "rb") as fp:
        head = fp.read(64)
        if head.startswith(b"\xff\xd8\xff"):
            return "image"
        if head[:4] == b"RIFF" and head[8:12] == b"WEBP":
            fp.seek(12)
            chunks = set(webp_chunks(fp, os.fstat(fp.fileno()).st_size))
            if b"VP8 " not in chunks:
                return "lossless"
            return "animation" if b"ANMF" in chunks else "image"
        if head[4:8] == b"ftyp":
            brand = head[8:12]
            if brand == b"avif":
                fp.seek(0)
                data = fp.read(1 << 16)
                pos = data.find(b"av1C")
                if pos < 0 or data[pos+6:pos+7] >= b"\x80" or \
                        data[pos+6:pos+7] and data[pos+6] & 0x40:
                    raise Keep("AVIF with more than 8 bits")
                return "image"
            if brand in {b"avis", b"heic", b"heix", b"mif1", b"msf1",
                         b"hevc"}:
                raise Keep(brand.decode().strip().upper())
            if brand.startswith(b"M4A") or ext in {".m4a", ".m4b"}:
                raise Keep("audio")
            return "mov" if brand == b"qt  " else "video"
        if head[:4] == b"\x1a\x45\xdf\xa3":
            return "video" if b"webm" in head else "mkv"
        if head[:3] == b"FLV" or head[:4] in {
                b"\x00\x00\x01\xba", b"\x30\x26\xb2\x75"}:
            return "video"
        if head[:4] == b"RIFF" and head[8:12] == b"AVI ":
            return "avi"
        if head[:2] == b"\xff\x0a" or head[4:8] == b"JXL ":
            raise Keep("JPEG XL")
        if ext in {".ts", ".m2ts"} and head[:1] == b"\x47":
            return "video"
        if ext in {".mp3", ".aac", ".ogg", ".oga", ".opus", ".wma"}:
            raise Keep("audio")
    return "lossless"


def convert_image(src, out):
    from PIL import Image, ImageOps
    with Image.open(src) as im:
        if getattr(im, "n_frames", 1) > 1:
            raise Keep("several pictures in one file")
        if im.mode not in {"1", "L", "LA", "P", "RGB", "RGBA", "I;16"}:
            raise Keep(im.mode + " colours")
        icc = im.info.get("icc_profile")
        dpi = im.info.get("dpi")
        im.load()
        # not all programs follow a rotation given in a .png
        im = ImageOps.exif_transpose(im)
        exif = im.getexif()
        options = {"icc_profile": icc} if icc else {}
        if exif:
            options["exif"] = exif
        if dpi and all(0 < float(n) < 1e5 for n in dpi):
            options["dpi"] = tuple(map(float, dpi))
        im.save(out + ".png", "PNG", **options)
    with Image.open(out + ".png") as new:
        if new.size != im.size or new.mode != im.mode or \
                new.tobytes() != im.tobytes() or \
                new.info.get("icc_profile") != icc:
            raise Keep("the copy was not exact")
    return ".png"


def frames_of(im):
    for num in range(im.n_frames):
        im.seek(num)
        im.load()
        yield im.convert("RGBA"), im.info.get("duration", 0)


def convert_animation(src, out):
    from PIL import Image
    with Image.open(src) as im:
        loop = im.info.get("loop", 0)
        icc = im.info.get("icc_profile")
        durations = [duration for _, duration in frames_of(im)]
        frames = (frame for frame, _ in frames_of(im))
        first = next(frames)
        first.save(
            out + ".webp", "WEBP", save_all=True, append_images=frames,
            duration=durations, loop=loop, lossless=True, exact=True,
            quality=50, method=2, icc_profile=icc or b"")
        with Image.open(out + ".webp") as new:
            if new.n_frames != im.n_frames:
                raise Keep("the copy was not exact")
            for a, b in zip(frames_of(im), frames_of(new)):
                if a[1] != b[1] or a[0].tobytes() != b[0].tobytes():
                    raise Keep("the copy was not exact")
    return ".webp"


children = set()


def ffmpeg(*args, check=True):
    """Run ffmpeg, returning (output, messages)"""
    options = {}
    if os.name == "nt":
        options["creationflags"] = subprocess.CREATE_NO_WINDOW
    try:
        process = subprocess.Popen(
            ("ffmpeg", "-nostdin", "-hide_banner", *args),
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, **options)
    except OSError:
        raise Keep("ffmpeg is missing")
    children.add(process)
    try:
        out, err = process.communicate()
    finally:
        children.discard(process)
    err = err.decode("utf-8", "replace")
    if check and process.returncode:
        raise Keep("ffmpeg: " + (err.strip().splitlines() or ["failed"])[-1])
    return out.decode("utf-8", "replace"), err


def source(path):
    """A file as ffmpeg's input, which takes some names for addresses"""
    return "file:" + path


def describe(path):
    """Video codecs and rotation"""
    _, info = ffmpeg("-i", source(path), check=False)
    return (re.findall(r"Stream #.*?: Video: (\w+)", info),
            re.findall(r"rotation of (\S+) degrees", info))


def hashes(path, *codec):
    """Checksums of all picture and sound streams"""
    return ffmpeg(
        "-v", "error", "-noautorotate", "-i", source(path),
        "-map", "0:v?", "-map", "0:a?", *codec, "-c:a", "copy",
        "-f", "streamhash", "-hash", "sha256", "-")[0]


def convert_video(src, out, kind, full):
    codecs, rotation = describe(src)
    if not codecs:
        raise Keep("audio")
    picture = ("-c:v", "copy")
    if full and not LOSSLESS.issuperset(codecs):
        picture = ("-c:v", "ffv1", "-level", "3", "-g", "1", "-slices", "16",
                   "-slicecrc", "1", "-fps_mode", "passthrough")
    elif kind != "video":
        raise Keep()  # already .mkv, .mov or .avi

    dest = out + ".mkv"
    for subtitles in ("copy", "srt"):  # .mkv cannot hold those of an .mp4
        try:
            ffmpeg("-v", "error", "-y", "-noautorotate", "-i", source(src),
                   "-map", "0", "-map", "-0:d?", *picture, "-c:a", "copy",
                   "-c:s", subtitles, source(dest))
            break
        except Keep:
            if subtitles == "srt":
                raise
    compare = ("-c:v", "copy") if picture[1] == "copy" else \
        ("-fps_mode", "passthrough")
    if hashes(src, *compare) != hashes(dest, *compare) or \
            describe(dest)[1] != rotation:
        raise Keep("the copy was not exact")
    return ".mkv"


def convert_frames(srcs, frames, out):
    """Join the pictures of an animation"""
    with tempfile.TemporaryDirectory(dir=os.path.dirname(out)) as tmp:
        if len(srcs) == 1:
            with zipfile.ZipFile(srcs[0]) as archive:
                files = [archive.read(f["file"]) for f in frames]
        else:
            files = []
            for src in srcs:
                with open(src, "rb") as fp:
                    files.append(fp.read())
        if len(files) != len(frames):
            raise Keep("frames are missing")
        png = [data.startswith(b"\x89PNG") for data in files]
        if any(png) != all(png):
            raise Keep("frames of different types")
        ext = ".png" if png[0] else ".jpg"
        lines = ["ffconcat version 1.0"]
        for num, (data, frame) in enumerate(zip(files, frames)):
            with open(os.path.join(tmp, f"{num}{ext}"), "wb") as fp:
                fp.write(data)
            lines += (f"file {num}{ext}",
                      "option framerate 1000",  # times in milliseconds
                      f"duration {int(frame['delay']) / 1000:.3f}")
        listing = os.path.join(tmp, "list.txt")
        with open(listing, "w") as fp:
            fp.write("\n".join(lines) + "\n")
        dest = out + ".mkv"
        # without a duration, the last frame would only flash up
        last = int(frames[-1]["delay"])
        ffmpeg("-v", "error", "-y", "-f", "concat", "-safe", "0",
               "-i", source(listing), "-c", "copy",
               "-bsf:v", f"setts=duration={last}/1000/TB", source(dest))
        # take it apart again
        back = os.path.join(tmp, "back")
        os.mkdir(back)
        ffmpeg("-v", "error", "-i", source(dest), "-c", "copy",
               "-fps_mode", "passthrough", "-start_number", "0",
               "-f", "image2", source(os.path.join(back, "%d" + ext)))
        for num, data in enumerate(files):
            with open(os.path.join(back, f"{num}{ext}"), "rb") as fp:
                if fp.read() != data:
                    raise Keep("the copy was not exact")
    return ".mkv"


def convert(item, full):
    srcs, out = item["srcs"], item["out"]
    if item.get("frames"):
        return convert_frames(srcs, item["frames"], out)
    kind = item["kind"]
    if kind == "image":
        return convert_image(srcs[0], out)
    if kind == "animation":
        return convert_animation(srcs[0], out)
    return convert_video(srcs[0], out, kind, full)


def main(events):
    """Read one job from stdin and report a result for every file"""
    line = sys.stdin.buffer.readline()
    if not line.strip():
        return 0
    job = json.loads(line)
    full = job["mode"] == "full"

    def stop_with_parent():
        fd = sys.stdin.fileno()
        try:
            while os.read(fd, 1024):
                pass
        except OSError:
            pass
        for process in list(children):
            try:
                process.kill()
            except OSError:
                pass
        os._exit(1)
    threading.Thread(target=stop_with_parent, daemon=True).start()

    def work(item):
        events.emit("start", id=item["id"])
        try:
            ext = convert(item, full)
            events.emit("converted", id=item["id"], ext=ext)
            return
        except Keep as exc:
            msg = str(exc)
        except ImportError:
            msg = "Pillow is missing"
        except Exception as exc:
            msg = f"{exc.__class__.__name__}: {exc}"
        for ext in (".png", ".webp", ".mkv"):
            try:
                os.unlink(item["out"] + ext)
            except OSError:
                pass
        events.emit("kept", id=item["id"], msg=msg)

    # pictures need a lot of memory, and ffmpeg has threads of its own
    cores = os.cpu_count() or 2
    with ThreadPoolExecutor(min(cores, 6)) as images, \
            ThreadPoolExecutor(1 if full else 2) as videos:
        for item in job["files"]:
            pool = videos
            if not item.get("frames"):
                try:
                    kind = item["kind"] = sniff(item["srcs"][0])
                except (Keep, OSError) as exc:
                    events.emit("kept", id=item["id"], msg=str(exc))
                    continue
                if kind == "lossless" or \
                        not full and kind in {"mkv", "mov", "avi"}:
                    events.emit("kept", id=item["id"], msg="")
                    continue
                if kind in {"image", "animation"}:
                    pool = images
            pool.submit(work, item)
    return 0

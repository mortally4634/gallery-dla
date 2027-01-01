#!/usr/bin/env python3
# -*- coding: utf-8 -*-

"""Tests for the converter. They need Pillow and ffmpeg"""

import io
import os
import sys
import json
import zipfile
import tempfile
import unittest
import subprocess

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import gdla_convert as gc  # noqa: E402
from PIL import Image, ImageCms, features  # noqa: E402


def picture(size=(64, 48), shift=0, mode="RGB"):
    im = Image.radial_gradient("L").resize(size)
    return Image.merge("RGB", (
        im, im.transpose(Image.Transpose.ROTATE_180),
        im.point(lambda v: (v * 3 + shift) % 256))).convert(mode)


def ffmpeg(*args):
    subprocess.run(("ffmpeg", "-v", "error", "-y", *args), check=True)


class TestConvert(unittest.TestCase):

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = tmp.name
        self.out = self.path("out")

    def path(self, name):
        return os.path.join(self.dir, name)

    def convert(self, path, full=False, **item):
        if "frames" not in item:
            item["kind"] = gc.sniff(path)
        return self.out + gc.convert(
            {"srcs": [path], "out": self.out, **item}, full)

    def video(self, name, *args):
        ffmpeg("-f", "lavfi", "-i", "testsrc=d=1:s=64x48:r=10",
               "-f", "lavfi", "-i", "sine=d=1", *args, self.path(name))
        return self.path(name)

    def test_jpeg(self):
        src = self.path("a.jpg")
        icc = ImageCms.ImageCmsProfile(
            ImageCms.createProfile("sRGB")).tobytes()
        exif = Image.Exif()
        exif[0x0112] = 6  # turned by 90 degrees
        exif[0x010E] = "a note"
        picture().save(src, quality=70, icc_profile=icc, exif=exif)
        with Image.open(self.convert(src)) as new, Image.open(src) as old:
            self.assertEqual(new.format, "PNG")
            self.assertEqual(new.size, (48, 64))
            self.assertEqual(
                new.tobytes(),
                old.transpose(Image.Transpose.ROTATE_270).tobytes())
            self.assertEqual(new.info["icc_profile"], icc)
            self.assertEqual(new.getexif().get(0x010E), "a note")
            self.assertNotIn(0x0112, new.getexif())

    def test_gray(self):
        src = self.path("a.jpg")
        picture(mode="L").save(src)
        with Image.open(self.convert(src)) as new:
            self.assertEqual(new.mode, "L")

    def test_cmyk_is_kept(self):
        src = self.path("a.jpg")
        picture(mode="CMYK").save(src)
        with self.assertRaisesRegex(gc.Keep, "CMYK"):
            self.convert(src)

    def test_cut_off(self):
        src = self.path("a.jpg")
        picture((640, 480)).save(src)
        with open(src, "r+b") as fp:
            fp.truncate(os.path.getsize(src) // 2)
        with self.assertRaises(OSError):
            self.convert(src)

    def test_webp(self):
        src = self.path("a.webp")
        picture(mode="RGBA").save(src, quality=50)
        self.assertEqual(self.convert(src)[-4:], ".png")
        picture().save(src, lossless=True)
        self.assertEqual(gc.sniff(src), "lossless")

    def test_animated_webp(self):
        src = self.path("a.webp")
        frames = [picture(shift=n * 40) for n in range(4)]
        frames[0].save(src, save_all=True, append_images=frames[1:],
                       duration=[50, 70, 90, 110], loop=2, quality=40)
        self.assertEqual(gc.sniff(src), "animation")
        new = self.convert(src)
        self.assertEqual(gc.sniff(new), "lossless")
        with Image.open(new) as im:
            self.assertEqual(im.n_frames, 4)
            self.assertEqual(im.info["loop"], 2)
        frames[0].save(src, save_all=True, append_images=frames[1:],
                       lossless=True)
        self.assertEqual(gc.sniff(src), "lossless")

    @unittest.skipUnless("avif" in features.modules, "this Pillow has no AVIF")
    def test_avif(self):
        src = self.path("a.avif")
        picture().save(src, quality=60)
        self.assertEqual(self.convert(src)[-4:], ".png")

    def test_mp4(self):
        with open(self.path("s.srt"), "w") as fp:
            fp.write("1\n00:00:00,000 --> 00:00:00,900\nhello\n")
        src = self.video(
            "a'b %d.mp4", "-i", self.path("s.srt"), "-pix_fmt", "yuv420p",
            "-c:a", "aac", "-c:s", "mov_text", "-bf", "2")
        new = self.convert(src)
        codec = ("-c:v", "copy")
        self.assertIn("SHA256", gc.hashes(src, *codec))
        self.assertEqual(gc.hashes(src, *codec), gc.hashes(new, *codec))
        self.assertIn("Subtitle", gc.ffmpeg("-i", new, check=False)[1])

    def test_rotated_video(self):
        plain = self.video("a.mp4", "-pix_fmt", "yuv420p")
        src = self.path("r.mp4")
        ffmpeg("-display_rotation", "90", "-i", plain, "-c", "copy", src)
        self.assertEqual(len(gc.describe(src)[1]), 1)
        self.assertEqual(
            gc.describe(self.convert(src)), gc.describe(src))

    def test_webm(self):
        src = self.video("a.webm", "-c:v", "libvpx", "-c:a", "libopus")
        self.assertEqual(gc.describe(self.convert(src))[0], ["vp8"])

    def test_good_containers_are_kept(self):
        for name in ("a.mkv", "a.mov", "a.avi"):
            with self.assertRaisesRegex(gc.Keep, "^$"):
                self.convert(self.video(name, "-pix_fmt", "yuv420p"))

    def test_full(self):
        src = self.video("a.mov", "-pix_fmt", "yuv420p", "-c:a", "aac")
        new = self.convert(src, True)
        self.assertEqual(gc.describe(new)[0], ["ffv1"])
        with self.assertRaisesRegex(gc.Keep, "^$"):
            self.convert(new, True)

    def test_sound_is_kept(self):
        ffmpeg("-f", "lavfi", "-i", "sine=d=1", self.path("a.mp3"))
        ffmpeg("-f", "lavfi", "-i", "sine=d=1", self.path("b.mp4"))
        for name in ("a.mp3", "b.mp4"):
            with self.assertRaisesRegex(gc.Keep, "audio"):
                self.convert(self.path(name))

    def frames(self, ext):
        for num in range(3):
            buffer = io.BytesIO()
            picture(shift=num * 50).save(
                buffer, {"jpg": "JPEG", "png": "PNG"}[ext])
            yield {"file": f"{num:06}.{ext}", "delay": 100 + 50 * num}, \
                buffer.getvalue()

    def test_animation(self):
        for ext in ("jpg", "png"):
            frames, files = zip(*self.frames(ext))
            paths = []
            for num, data in enumerate(files):
                paths.append(self.path(f"1_ugoira{num}.{ext}"))
                with open(paths[-1], "wb") as fp:
                    fp.write(data)
            new = self.convert("", srcs=paths, frames=frames)
            times = subprocess.check_output((
                "ffprobe", "-v", "error", "-show_entries", "packet=pts_time",
                "-of", "csv=p=0", new)).decode().split()
            self.assertEqual([float(t.strip(",")) for t in times],
                             [0, .1, .25])
            self.assertIn("Duration: 00:00:00.45",
                          gc.ffmpeg("-i", new, check=False)[1])

    def test_animation_in_a_zip(self):
        frames, files = zip(*self.frames("jpg"))
        with zipfile.ZipFile(self.path("a.zip"), "w") as archive:
            for frame, data in zip(frames, files):
                archive.writestr(frame["file"], data)
        self.assertEqual(
            self.convert(self.path("a.zip"), frames=frames)[-4:], ".mkv")

    def test_process(self):
        picture().save(self.path("a.jpg"))
        with open(self.path("b.jpg"), "wb") as fp:
            fp.write(b"\xff\xd8\xff nothing")
        picture().save(self.path("c.webp"), lossless=True)
        job = {"mode": "on", "files": [
            {"id": n, "srcs": [self.path(name)], "out": self.path(str(n))}
            for n, name in enumerate(("a.jpg", "b.jpg", "c.webp"))]}
        engine = os.path.join(os.path.dirname(gc.__file__), "gdla_engine.py")
        process = subprocess.Popen(
            (sys.executable, "-B", engine, "convert"),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        process.stdin.write(json.dumps(job).encode() + b"\n")
        process.stdin.flush()
        events = {e["id"]: e for e in map(json.loads, process.stdout)
                  if e["t"] != "start"}
        process.stdin.close()
        process.stdout.close()
        process.wait()
        self.assertEqual([events[n]["t"] for n in range(3)],
                         ["converted", "kept", "kept"])
        self.assertTrue(events[1]["msg"])
        self.assertEqual(events[2]["msg"], "")


if __name__ == "__main__":
    unittest.main()

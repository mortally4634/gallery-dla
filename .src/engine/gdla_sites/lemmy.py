# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Extractors for Lemmy instances, using their public API"""

from gallery_dl.extractor.common import Extractor, Message
from gallery_dl import text

BASE_PATTERN = (
    r"(?:lemmy:(?:https?://)?([^/?#]+)|(?:https?://)?("
    r"(?:www\.)?lemmy\.[\w.-]+|(?:[\w-]+\.)?lemmy\.\w+|sh\.itjust\.works|"
    r"lemm\.ee|programming\.dev|feddit\.\w+|beehaw\.org|"
    r"discuss\.tchncs\.de|hexbear\.net|lemmygrad\.ml|infosec\.pub|"
    r"sopuli\.xyz|slrpnk\.net|lemdro\.id|aussie\.zone|jlai\.lu))")


class LemmyExtractor(Extractor):
    """Base class for lemmy extractors"""
    category = "lemmy"
    directory_fmt = ("{category}", "{community[name]}")
    filename_fmt = "{id}_{num}_{title[b:150]}.{extension}"
    archive_fmt = "{instance}_{id}_{num}"
    request_interval = (0.5, 1.0)

    def _init(self):
        self.instance = self.groups[0] or self.groups[1]
        self.root = "https://" + self.instance
        self.arg = text.unquote(self.groups[2])

    def items(self):
        for view in self.posts():
            post = view["post"]
            files = self._files(post)
            post.update({
                "title"    : post["name"],
                "author"   : view["creator"],
                "community": view["community"],
                "score"    : view["counts"]["score"],
                "comments" : view["counts"]["comments"],
                "date"     : self.parse_datetime_iso(post["published"]),
                "link"     : post.get("url"),
                "post_url" : f"{self.root}/post/{post['id']}",
                "instance" : self.instance,
                "count"    : len(files),
            })
            yield Message.Directory, "", post
            for post["num"], url in enumerate(files, 1):
                yield Message.Url, url, text.nameext_from_url(url, post)

    def _files(self, post):
        files = []
        if url := post.get("url"):
            path = url.partition("?")[0]
            if "/pictrs/image/" in url or path.lower().endswith((
                    ".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif",
                    ".mp4", ".webm")):
                files.append(url)
        if body := post.get("body"):
            for url in text.re(r"!\[[^\]]*\]\((https?://[^\s)]+)").findall(
                    body):
                if url not in files:
                    files.append(url)
        return files

    def _call(self, endpoint, params):
        return self.request_json(
            f"{self.root}/api/v3/{endpoint}", params=params)

    def _pagination(self, endpoint, params, key="posts"):
        params["limit"] = limit = 50
        params["page"] = 1
        while True:
            posts = self._call(endpoint, params)[key]
            yield from posts
            if len(posts) < limit:
                return
            params["page"] += 1


class LemmyPostExtractor(LemmyExtractor):
    """Extractor for single Lemmy posts"""
    subcategory = "post"
    pattern = BASE_PATTERN + r"/post/(\d+)"
    example = "https://lemmy.ml/post/12345"

    def posts(self):
        return (self._call("post", {"id": self.arg})["post_view"],)


class LemmyCommunityExtractor(LemmyExtractor):
    """Extractor for Lemmy communities"""
    subcategory = "community"
    pattern = BASE_PATTERN + r"/c/([^/?#]+)"
    example = "https://lemmy.ml/c/COMMUNITY"

    def posts(self):
        return self._pagination("post/list", {
            "community_name": self.arg, "sort": "New"})


class LemmyUserExtractor(LemmyExtractor):
    """Extractor for a Lemmy user's posts"""
    subcategory = "user"
    pattern = BASE_PATTERN + r"/u/([^/?#]+)"
    example = "https://lemmy.ml/u/USER"

    def posts(self):
        return self._pagination("user", {
            "username": self.arg, "sort": "New"})

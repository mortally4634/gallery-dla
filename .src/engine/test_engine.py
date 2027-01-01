#!/usr/bin/env python3
# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Tests for the gallery-dl adapter: python3 .src/engine/test_engine.py"""

import os
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path[:0] = [HERE, os.path.join(os.path.dirname(HERE), "gallery-dl")]

from gallery_dl import (  # noqa: E402
    config, cookies, exception, extractor, formatter, job)
from gallery_dl.extractor import deviantart  # noqa: E402
import gdla_engine  # noqa: E402
import gdla_sites  # noqa: E402

FEED = {"text-posts": "on", "reposts": "off", "own-replies": "self",
        "quoted": "off"}
USER = "https://x.com/someone/timeline"
POST = "https://x.com/someone/status/12345"
MASTODON = "https://mastodon.social/@someone"


class TestTune(unittest.TestCase):

    def setUp(self):
        config.clear()
        self.addCleanup(config.clear)

    def tune(self, url, user=(), given=(), replies=False, **feed):
        for path, key, value in user:
            config.set(path, key, value)
        extr = extractor.find(url)
        feed = {**FEED, **{k.replace("_", "-"): v for k, v in feed.items()}}
        gdla_sites.tune(
            extr, {"feed": feed, "given": given, "replies": replies})
        job.Job(extr)  # sets up the configuration paths
        return extr.config

    def check(self, conf, **expected):
        for key, value in expected.items():
            self.assertEqual(conf(key.replace("_", "-")), value, key)

    def test_twitter(self):
        self.check(self.tune(USER), text_tweets=True, retweets=False,
                   replies="self", quoted=False, sleep_request=1.5)

    def test_twitter_changed(self):
        self.check(
            self.tune(USER, text_posts="off", reposts="on",
                      own_replies="all", quoted="on"),
            text_tweets=False, retweets=True, replies=True, quoted=True)

    def test_single_post_is_always_kept(self):
        conf = self.tune(POST, text_posts="off", own_replies="none",
                         given=("text-posts", "own-replies"))
        self.check(conf, text_tweets=True, replies=True, quoted=True,
                   sleep_request=0)

    def test_conversation_keeps_the_delay(self):
        self.check(self.tune(POST, replies=True),
                   conversations="accessible", sleep_request=1.5)

    def test_search_has_no_own_threads(self):
        url = "https://x.com/search?q=cats"
        self.check(self.tune(url), replies=True)
        config.clear()
        self.check(self.tune(url, own_replies="none"), replies=False)

    def test_bluesky_keeps_text_posts(self):
        url = "https://bsky.app/profile/someone.test"
        self.check(self.tune(url), include="posts", quoted=False)
        for feed, want in (({"text_posts": "off"}, "media"),
                           ({"own_replies": "all"}, "replies")):
            config.clear()
            self.check(self.tune(url, **feed), include=want)

    def test_mastodon(self):
        self.check(self.tune(MASTODON), text_posts=True, replies=True,
                   reblogs=False, cards=True)
        config.clear()
        self.check(self.tune(MASTODON, own_replies="none", reposts="on"),
                   replies=False, reblogs=True)
        config.clear()
        self.check(self.tune(MASTODON + "/123", own_replies="none"),
                   replies=True, reblogs=True)

    def test_user_configuration_wins(self):
        for path in (("extractor",), ("extractor", "twitter"),
                     ("extractor", "twitter", "timeline")):
            with self.subTest(path=path):
                config.clear()
                self.check(
                    self.tune(USER, [(path, "quoted", True),
                                     (path, "sleep-request", 9)]),
                    quoted=True, sleep_request=9, text_tweets=True)
        config.clear()
        self.check(self.tune(
            MASTODON, [(("extractor", "mastodon"), "replies", False),
                       (("extractor", "mastodon.social"), "cards", False)]),
            replies=False, cards=False)

    def test_given_setting_wins_over_configuration(self):
        conf = self.tune(
            USER, [(("extractor", "twitter"), "retweets", False)],
            given=("reposts",), reposts="on")
        self.check(conf, retweets=True)

    def test_other_sites_are_left_alone(self):
        self.tune("https://imgur.com/a/abcde")
        self.assertIsNone(config.get(("extractor", "imgur"), "replies"))


class TestNames(unittest.TestCase):

    def test_twitter_names(self):
        gdla_sites.patch()
        fmt = formatter.parse(
            extractor.twitter.TwitterTimelineExtractor.filename_fmt
        ).format_map
        post = {"tweet_id": 1, "num": 2, "extension": "jpg"}
        self.assertEqual(fmt({**post, "filename": "Gab_c"}), "1_Gab_c.jpg")
        self.assertEqual(fmt(post), "1_2.jpg")
        self.assertIn("avatar", extractor.twitter.
                      TwitterAvatarExtractor.filename_fmt)


class TestQuality(unittest.TestCase):

    def setUp(self):
        config.clear()
        self.addCleanup(config.clear)

    def test_best_version(self):
        for url, animations, key, value in (
            ("https://danbooru.donmai.us/posts/1", True, "ugoira", True),
            ("https://danbooru.donmai.us/posts/1", False, "ugoira", None),
            ("https://www.pixiv.net/artworks/1", True, "ugoira", "original"),
            ("https://kemono.cr/patreon/user/1", True, "original", True),
            ("https://imgur.com/abcdefg", True, "mp4", False),
        ):
            config.clear()
            extr = extractor.find(url)
            gdla_sites.tune(extr, {"animations": animations})
            job.Job(extr)
            self.assertEqual(extr.config(key), value, url)

    def test_deviantart_limit(self):
        """A refused original must not end the whole download"""
        with mock.patch.object(deviantart.DeviantartExtractor,
                               "_extract_content"):
            def extract(self, deviation):
                if self.original:
                    raise exception.AuthorizationError("limit")
                return "preview"
            deviantart.DeviantartExtractor._extract_content = extract
            gdla_sites.patch()
            extr = mock.Mock(original=True)
            call = deviantart.DeviantartExtractor._extract_content
            self.assertEqual(call(extr, {"index": 1}), "preview")
            self.assertTrue(extr.original)
            extr.log.warning.assert_called_once()


class TestDescribe(unittest.TestCase):

    def test_twitter(self):
        post = gdla_sites.describe("twitter", {
            "tweet_id": 5, "reply_id": 4, "quoted_id": 0, "retweet_id": 0,
            "content": "hi", "author": {
                "name": "me", "nick": "Me", "profile_image": "https://a/b"}})
        self.assertEqual(
            (post["id"], post["reply"], post["avatar"], post["link"]),
            ("5", "4", "https://a/b", "https://x.com/me/status/5"))
        self.assertNotIn("quotes", post)
        self.assertNotIn("repost", post)

    def test_bluesky_reply(self):
        post = gdla_sites.describe("bluesky", {
            "post_id": "abc", "text": "hi", "author": {"handle": "a.b"},
            "reply": {"parent": {"uri": "at://did/app.bsky.feed.post/xyz"}}})
        self.assertEqual((post["id"], post["reply"]), ("abc", "xyz"))


class TestPatreon(unittest.TestCase):

    def test_campaign_id(self):
        """Creators are found without loading the web page"""
        from gallery_dl.extractor import patreon, twitter
        cls = patreon.PatreonCreatorExtractor
        with mock.patch.object(cls, "_get_campaign_id",
                               lambda *args: "from page"), \
                mock.patch.object(twitter.TwitterExtractor, "filename_fmt"):
            gdla_sites.patch()
            extr = extractor.find("https://www.patreon.com/cw/Some_One")
            reply = {"data": [
                {"id": "1", "attributes": {"vanity": "other"}},
                {"id": "2", "attributes": {"vanity": "some_one"}}]}
            asked = []

            def request(url, **kwargs):
                asked.append(url)
                return reply
            extr.request_json = request
            find = extr._get_campaign_id
            self.assertEqual(find("Some_One", {}), "2")
            self.assertIn("filter[vanity]=Some_One&", asked[0])
            self.assertEqual(find("unknown", {}), "from page")
            self.assertEqual(find("id:5", {}), "from page")
            self.assertEqual(find(None, {"u": "7"}), "from page")
            self.assertEqual(len(asked), 2)
            reply.clear()
            self.assertEqual(find("Some_One", {}), "from page")


class TestCookies(unittest.TestCase):

    @unittest.skipIf(sys.platform in ("win32", "darwin"), "Linux only")
    def test_flatpak_librewolf(self):
        with tempfile.TemporaryDirectory() as home, \
                mock.patch.dict(os.environ, {
                    "HOME": home, "XDG_CONFIG_HOME": home + "/.config"}), \
                mock.patch.object(cookies, "_firefox_browser_directory",
                                  cookies._firefox_browser_directory):
            path = home + ("/.var/app/io.gitlab.librewolf-community"
                           "/.librewolf/abc.default")
            os.makedirs(path)
            open(path + "/cookies.sqlite", "w").close()
            gdla_engine.add_flatpak(cookies)
            self.assertEqual(
                cookies._find_most_recently_used_file(
                    cookies._firefox_browser_directory("librewolf"),
                    "cookies.sqlite"),
                path + "/cookies.sqlite")

    def test_running_browser(self):
        """Cookies a running browser has not merged yet must be found"""
        import sqlite3
        with tempfile.TemporaryDirectory() as root, \
                mock.patch.object(cookies, "_find_most_recently_used_file",
                                  cookies._find_most_recently_used_file), \
                mock.patch.object(cookies.DatabaseConnection, "__enter__",
                                  cookies.DatabaseConnection.__enter__):
            gdla_engine.read_newest(cookies)
            dbs = {}
            for name in ("old", "used"):
                os.mkdir(os.path.join(root, name))
                path = os.path.join(root, name, "cookies.sqlite")
                db = dbs[name] = sqlite3.connect(path, isolation_level=None)
                db.execute("PRAGMA journal_mode=WAL")
                db.execute("CREATE TABLE moz_cookies (name, value, host, path,"
                           " isSecure, expiry, originAttributes)")
                db.execute("INSERT INTO moz_cookies VALUES "
                           "('a', ?, '.x.com', '/', 1, 0, '')", (name,))
                db.execute("PRAGMA wal_checkpoint(TRUNCATE)")
                os.utime(path, (1000, 1000 if name == "used" else 2000))
            dbs["used"].execute("UPDATE moz_cookies SET value = 'new login'")
            before = os.stat(os.path.join(root, "used", "cookies.sqlite"))

            def read(path):
                return [c.value for c in
                        cookies.load_cookies(("firefox", path))]
            # the profile in use, although its main file is older
            self.assertEqual(read(root), ["new login"])
            self.assertEqual(read(os.path.join(root, "old")), ["old"])
            after = os.stat(os.path.join(root, "used", "cookies.sqlite"))
            self.assertEqual(before.st_mtime_ns, after.st_mtime_ns)
            for db in dbs.values():
                db.close()


if __name__ == "__main__":
    unittest.main()

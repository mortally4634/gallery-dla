# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Site modules and tuning that gallery-dl itself does not have"""

MODULES = ("lemmy",)

# Options for keeping whole posts instead of only their media. A user's own
# gallery-dl configuration takes precedence.
DEFAULTS = {
    "twitter"  : {"cards": True, "sleep-request": 1.5},
    "bluesky"  : {"metadata": "facets"},
    "mastodon" : {"cards": True},
    "tumblr"   : {"inline": True},
    "weibo"    : {"text": True, "movies": True},
    "facebook" : {"author-followups": True},
    "instagram": {"metadata": True},
    "tiktok"   : {"photos": True, "audio": True},
    # the best these sites have
    "deviantart": {"original": True, "quality": "png"},
    "kemono"   : {"original": True},
    "khinsider": {"format": "flac"},
    "luscious" : {"gif": True},
    "reactor"  : {"gif": True},
    "imgur"    : {"mp4": False},
}

# all frames of an animation, to be joined without changing them
ANIMATIONS = {
    "pixiv"   : {"ugoira": "original"},
    "Danbooru": {"ugoira": True},
}

# extra options when replies were asked for
REPLIES = {
    "twitter"  : {"conversations": "accessible"},
    "bluesky"  : {"depth": "50"},
}

# gallery-dl's names for the options that choose what to keep of a feed
FEED = {
    "text-posts": {"twitter": "text-tweets", "mastodon": "text-posts",
                   "misskey": "text-posts"},
    "reposts"   : {"twitter": "retweets", "nitter": "retweets",
                   "bluesky": "reposts", "mastodon": "reblogs",
                   "misskey": "renotes", "weibo": "retweets"},
    "quoted"    : {"twitter": "quoted", "nitter": "quoted",
                   "bluesky": "quoted"},
}

# A link to a single post always gets that post, whatever is left out of
# feeds. Without this, a link to somebody's reply would save nothing.
SINGLE = {
    "twitter" : ("tweet", {"text-tweets": True, "quoted": True,
                           "retweets": True, "replies": True}),
    "nitter"  : ("tweet", {"quoted": True, "retweets": True}),
    "bluesky" : ("post", {"quoted": True}),
    "mastodon": ("status", {"text-posts": True, "reblogs": True,
                            "replies": True}),
    "misskey" : ("note", {"text-posts": True, "renotes": True,
                          "replies": True}),
}


def feed_options(category, feed):
    """Translate feed settings to a site's options

    Returns {option: (value, name of the setting it comes from)}
    """
    options = {}
    for setting, names in FEED.items():
        if category in names and setting in feed:
            options[names[category]] = (feed[setting] == "on", setting)

    replies = feed.get("own-replies")
    if replies and category == "twitter":
        options["replies"] = (
            {"all": True, "none": False}.get(replies, "self"), "own-replies")
    elif replies and category in {"mastodon", "misskey"}:
        # these cannot tell threads from replies to others
        options["replies"] = (replies != "none", "own-replies")
    elif category == "bluesky":
        # its default feed leaves out posts without media
        if replies == "all":
            options["include"] = ("replies", "own-replies")
        else:
            options["include"] = (
                "media" if feed.get("text-posts") == "off" else "posts",
                "text-posts")
    return options


def tune(extr, opts):
    """Apply defaults and feed settings to gallery-dl's configuration"""
    from gallery_dl import config
    category = extr.basecategory or extr.category
    path = ("extractor", category)
    given = opts.get("given") or ()

    options = {key: (value, None) for key, value in
               DEFAULTS.get(category, {}).items()}
    if opts.get("animations"):
        for key, value in ANIMATIONS.get(category, {}).items():
            options[key] = (value, None)
    options.update(feed_options(category, opts.get("feed") or {}))
    if opts.get("replies"):
        for key, value in REPLIES.get(category, {}).items():
            options[key] = (value, "replies")

    # look at all of the user's own options before changing any
    free = {key for key, (_, setting) in options.items()
            if setting in given or config.interpolate(path, key) is None}
    single, always = SINGLE.get(category, (None, {}))
    always = {key: value for key, value in always.items()
              if key in free or key not in options}
    if category == "twitter":
        if "sleep-request" in free and not opts.get("replies"):
            always["sleep-request"] = 0  # only two or three requests
        if "replies" in free and options["replies"][0] == "self":
            # there is no account whose threads these could be
            for sub in ("search", "hashtag", "home", "list", "community"):
                config.setdefault(path + (sub,), "replies", True)

    for key in free:
        config.set(path, key, options[key][0])
    for key, value in always.items():
        config.setdefault(path + (single,), key, value)


def patch():
    """Adjust site modules"""
    from gallery_dl import exception
    from gallery_dl.downloader import http, ytdl
    from gallery_dl.extractor import deviantart, twitter, patreon

    # .mkv holds every combination of streams, so none has to be converted
    ytdl.compatible_formats = lambda formats: False

    # A small file whose size the server does not tell can be read completely
    # while its type is checked. gallery-dl then takes it for an empty one.
    for name in ("receive", "_receive_rate"):
        def wrap(receive):
            def receive_rest(self, fp, content, size, offset):
                done = receive(self, fp, content, size, offset)
                if not done and size is None and \
                        0 < offset <= self.chunk_size:
                    return offset
                return done
            return receive_rest
        setattr(http.HttpDownloader, name,
                wrap(getattr(http.HttpDownloader, name)))

    # DeviantArt only gives out a few original files a week. Without this,
    # the first one it refuses would end the whole download.
    extract = deviantart.DeviantartExtractor._extract_content

    def extract_content(self, deviation):
        try:
            return extract(self, deviation)
        except exception.AuthorizationError:
            if not self.original:
                raise
        self.log.warning(
            "%s: DeviantArt refused the original file, "
            "saving the largest picture it shows", deviation["index"])
        original, self.original = self.original, False
        try:
            return extract(self, deviation)
        finally:
            self.original = original

    deviantart.DeviantartExtractor._extract_content = extract_content

    # name X's files after the post and X's own name for the file
    twitter.TwitterExtractor.filename_fmt = \
        "{tweet_id}_{filename|num}.{extension}"

    # Patreon shows a browser check on its web pages. gallery-dl only needs
    # them to find a creator's ID, which the API it uses for posts has too.
    from_page = patreon.PatreonCreatorExtractor._get_campaign_id

    def campaign_id(self, creator, params):
        if creator and not creator.startswith("id:") and not (
                params.keys() & {"c", "campaign_id", "u"}):
            url = (f"{self.root}/api/campaigns?filter[vanity]="
                   f"{text.escape(text.unquote(creator))}"
                   "&fields[campaign]=vanity&json-api-version=1.0")
            try:
                for item in self.request_json(url)["data"]:
                    vanity = item["attributes"].get("vanity") or ""
                    if vanity.lower() == text.unquote(creator).lower():
                        return item["id"]
            except Exception as exc:
                self.log.debug("%s: %s", exc.__class__.__name__, exc)
        return from_page(self, creator, params)

    from gallery_dl import text
    patreon.PatreonCreatorExtractor._get_campaign_id = campaign_id


LINKS = {
    "twitter": "https://x.com/{author[name]}/status/{tweet_id}",
    "bluesky": "https://bsky.app/profile/{author[handle]}/post/{post_id}",
    "tiktok" : "https://www.tiktok.com/@{user}/video/{id}",
    "reddit" : "https://www.reddit.com{permalink}",
}

AUTHOR = ("author", "user", "owner", "artist", "account", "creator",
          "uploader", "channel", "fullname", "username", "blog_name")
NAME = ("nick", "displayName", "display_name", "full_name", "fullname",
        "nickname", "title", "name", "username")
HANDLE = ("handle", "acct", "uniqueId", "screen_name", "username", "name")
TEXT = ("content", "selftext", "body", "text_raw", "text", "caption",
        "description", "desc", "summary")
AVATAR = ("profile_image", "avatar", "avatarUrl", "avatar_url",
          "profile_image_url", "profile_pic_url", "avatar_hd",
          "avatarLarger", "avatarMedium", "avatarThumb", "image_url")
ID = ("tweet_id", "post_id", "post_shortcode", "shortcode", "id",
      "gallery_id", "media_id")
STATS = {
    "likes"  : ("favorite_count", "likeCount", "favourites_count", "likes",
                "like_count", "reactions", "note_count", "attitudes_count",
                "score"),
    "reposts": ("retweet_count", "repostCount", "reblogs_count", "shares",
                "share_count", "reposts_count"),
    "replies": ("reply_count", "replyCount", "replies_count", "comments",
                "comment_count", "num_comments", "comments_count"),
    "views"  : ("view_count", "views", "play_count"),
}


def _first(data, keys, types=str):
    for key in keys:
        value = data.get(key)
        if value and isinstance(value, types) and value is not True:
            return value
    return None


def describe(category, kwdict):
    """Reduce a site's post data to what the offline view shows"""
    post = {}
    for key in AUTHOR:
        value = kwdict.get(key)
        if isinstance(value, dict):
            post["author"] = _first(value, NAME)
            post["handle"] = _first(value, HANDLE)
            post["avatar"] = _first(value, AVATAR)
        elif isinstance(value, (list, tuple)):
            post["author"] = ", ".join(v for v in value if isinstance(v, str))
        elif isinstance(value, str):
            post["author"] = value
        if post.get("author"):
            break
    if id := _first(kwdict, ID, (str, int)):
        post["id"] = str(id)
    for key, names in (("reply", ("reply_id", "in_reply_to_id")),
                       ("quotes", ("quoted_id",))):
        if id := _first(kwdict, names, (str, int)):
            post[key] = str(id)
    try:  # Bluesky
        post["reply"] = kwdict["reply"]["parent"]["uri"].rpartition("/")[2]
    except Exception:
        pass
    if kwdict.get("retweet_id") or kwdict.get("reblog"):
        post["repost"] = True
    post["title"] = _first(kwdict, ("title", "gallery_title", "manga"))
    post["text"] = _first(kwdict, TEXT)
    if date := kwdict.get("date"):
        post["date"] = str(date)

    try:
        post["link"] = LINKS[category].format_map(kwdict)
    except Exception:
        post["link"] = next((
            v for v in (kwdict.get(k) for k in (
                "post_url", "permalink_url", "webpage_url", "ap_id", "url"))
            if isinstance(v, str) and v.startswith("http")), None)
    for name, keys in STATS.items():
        value = _first(kwdict, keys, int)
        if value:
            post.setdefault("stats", {})[name] = value
    return {k: v for k, v in post.items() if v}

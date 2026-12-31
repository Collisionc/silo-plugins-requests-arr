# Sonarr, Radarr & Shelfarr Requests

A Silo plugin (`silo.requests.arr`) for movies, series, ebooks and audiobooks.

For books, it has [a page of its own](#request-books-page) in Silo's menu. For
Silo's own requests, choose how to use it under **Settings > Requests**.

| Run requests with | What the plugin does | Servers |
| --- | --- | --- |
| [Sonarr, Radarr & Shelfarr Requests](#run-requests-with-the-plugin) | Handles search for books, request forms, ordering and status | One Shelfarr server for books. Standard and 4K servers for Radarr and Sonarr, plus extra video servers for [rules](#rules-and-more-servers) |
| [Silo (built in)](#fulfill-requests-for-silos-built-in-system) | Orders what Silo's built-in system approved | Multiple connections, chosen by Silo's routing rules |

Running requests with the plugin requires a Silo server with
`request_system.v1`, which Silo 0.24 does not have. Without it, there is no
**Run requests with** in the settings, and books can be requested only on the
plugin's page. Without rule support, video requests go to the main servers.

## Request books page

**Request books** in Silo's menu opens a page to search Shelfarr, request ebooks
and audiobooks, and follow or cancel your own requests. It works with Silo 0.24
and later, whatever **Run requests with** says.

1. In Shelfarr, create a user token under **Profile > API tokens** with
   `search:read`, `requests:read` and `requests:write`. Prefer a dedicated
   account, because all Silo book orders are made by it. The API token in
   Shelfarr's own settings belongs to no account and cannot order.
2. In Silo, open this plugin under **Admin > Plugins**. Under **Shelfarr**, enter
   the base address, such as `http://shelfarr:5056` or
   `https://media.example.org/books`, and the token without the `Bearer`
   prefix. **Check connection** tests them.
3. Choose who can use the page: administrators (the default), administrators and
   the primary profile of every account, or everyone, including children's
   profiles. Then save.

Before you let others in:

- **No approvals.** Silo's request permissions, approvals, limits and ratings do
  not apply to the page. Whoever can use it can request any book that Shelfarr
  finds. Administrators see all requests in Shelfarr, not in Silo.
- **Menu.** Silo shows **Request books** to everyone who is signed in, and
  cannot hide it. The page tells those it is not for that they cannot request
  books. It opens only from the menu: a bookmark stops working after a few
  minutes.
- **What others learn.** Shelfarr receives the number of the Silo account and
  the ID of the profile with each request, but no names or email addresses.
  Browsers load the covers straight from the sites Shelfarr names, so those see
  the IP address of whoever searches, but not the address of Silo.

What the page shows:

- **Downloaded** means Shelfarr has the book. The page does not check Silo's
  libraries. The book appears in Silo after the next scan of a library that
  includes Shelfarr's output folder.
- **One request for all.** Shelfarr takes one request for each format of a book.
  If somebody else made it, or it was made outside the page, the book shows how
  that request is doing instead of a button.
- **Your requests** lists what the current profile requested on the page, as
  far as it is among the 100 most recent requests visible to the token. Nobody
  is notified when a book is downloaded.
- **Cancel** ends a request in Shelfarr and removes its unfinished download. It
  is too late once Shelfarr has the book or is finishing the download. Shelfarr
  also refuses it during a download it makes itself, without a download client.

## Run requests with the plugin

Silo controls permissions, limits and approvals. For books, see
[Shelfarr setup](#ebooks-and-audiobooks-with-shelfarr). For movies, series and
specific seasons, the plugin sends requests to Radarr or Sonarr and tracks
them until they arrive in the library.

- **Versions.** Standard, plus 4K when a 4K server is configured. One request
  can include both, and each version is tracked separately. If no version is
  chosen, the request defaults to Standard.
- **Seasons.** The form lists the seasons Silo knows and marks any already in
  the library or requested. Leaving all seasons unselected requests the whole
  series without specials. If Silo does not have a season list, the form asks
  for season numbers instead. When Sonarr numbers seasons differently, the
  plugin matches by first air date and episode count, falling back to season
  number. If the matching season in Sonarr is not clear yet, the request waits
  and checks again.
- **Status.** Requests show their current state, including waiting for approval,
  searching, downloading (with progress), not released yet, and available.
  Season requests show each season separately.
- **Actions.** Approve, decline with an optional reason, cancel, or try again
  after an error. Canceling never removes a title from Radarr or Sonarr.
- **Existing titles.** The plugin reuses titles already in Radarr or Sonarr. If
  files are missing, it turns on monitoring and searches. It never changes a
  title's quality profile.

### Set up Sonarr and Radarr

1. Install or update the plugin.
2. Open **Settings > Requests** and choose Sonarr, Radarr & Shelfarr Requests under **Run
   requests with**.
3. On the same page, open **Radarr** or **Sonarr** under **Plugin settings**.
   Enter the address and API key, then select **Check connection**. Choose a
   quality profile and root folder, then save. Connections added for Silo's
   built-in system are separate and not used here.
4. To offer 4K, add a separate 4K Radarr or 4K Sonarr server. Each server can
   hold a title only once, so one cannot serve both versions.

If you change a server's address, you must enter its API key again.

A Standard quality profile must not allow 2160p, so people without 4K access
cannot receive 4K versions. A 4K profile must allow 2160p. The plugin checks
this when you save and again before ordering. If a profile no longer matches,
the request notifies approvers and resumes automatically once the profile is
fixed.

Each video server has the same options as a built-in system connection: tags, search
right away, minimum availability, series type, season folders, metadata
language, whole-series monitoring policy, and anime overrides. Turning
**Monitor movies** off adds movies unmonitored without searching.

### Ebooks and audiobooks with Shelfarr

You can run Shelfarr alone or alongside the video servers. You need a Silo host
that implements [request-system search and actions](https://github.com/Silo-Server/silo-server/blob/feat/request-rules/internal/apiv2/request_system.go).
On other hosts, use the [Request books page](#request-books-page). The built-in
movie and series router cannot send books. A client also needs to expose book
search, or you can use the server API below.

1. In Shelfarr, create a user token as described for the
   [Request books page](#request-books-page). The plugin sends no Silo user
   names or email addresses.
2. In Silo, select **Sonarr, Radarr & Shelfarr Requests** under **Settings >
   Requests > Run requests with**. Open **Plugin settings > Shelfarr**.
3. Enter Shelfarr's address and the token, unless you did so for the page.
   **Check connection** tests the address and every scope the plugin
   needs. It does so with an empty search and an order without a book, which
   Shelfarr refuses, so nothing is searched or ordered. Save to enable
   **Ebooks** and **Audiobooks**.
4. Configure Silo permissions for each format. A request covers one format.
   Request the other separately. Profiles with a rating limit may see no
   results because Shelfarr does not provide a content rating.

On a compatible Silo host, use an authenticated Silo account and profile to
search with `GET /api/v2/request-system/search?media_type=ebook&query=Dune`.
Use `audiobook` for audio. Send the chosen result's complete `external_ids`
map and matching `media_type` to `POST /api/v2/request-system/actions` with
`action_id` and `kind` both set to `create`. Set `preview` to `true` to
check availability without ordering. For submission, omit `preview` and
include a new UUID in `submission_id`. Reuse it when repeating the same
submission. Follow the returned record IDs under `/api/v2/request-system/requests`.

Shelfarr's [v1 search API](https://shelfarr.org/getting-started.html#api-access)
returns up to 20 results. On selection, the plugin searches again by title and
author, then by ISBN or title alone, and accepts only a result with one of the
same work IDs. If the book is no longer found, search again.

- **Downloaded and Available.** **Downloaded** means Shelfarr has the book.
  **Available** means Silo also recognized it in the requester's library. Silo
  matches books by ISBN or Google Books ID, and a file can carry those of
  another edition. The plugin also passes on the Open Library and Hardcover
  work IDs, for hosts that can match by them. A book that is not recognized
  within a day is closed as **Downloaded**, and the requester is told. It still
  becomes **Available** if Silo recognizes it later. If this happens often,
  check the library path, scan and metadata. On hosts that do not track books,
  a finished book counts as **Available**.
- **Existing requests.** Before ordering, the plugin checks the 100 most recent
  requests visible to the token and follows a matching one that is still
  active. **Already requested** means another Shelfarr account requested the
  book. The plugin tries again until that request has finished or failed.
- **Nothing found.** Shelfarr repeats a search that found nothing, so **No
  release found yet** needs no action. Approvers are notified when Shelfarr
  stops searching.
- **Refused orders.** Approvers are told why, such as a missing scope. The
  order is sent again after an hour, then less often, down to once a day.
- **Unconfirmed orders.** If the connection breaks while an order is sent, the
  plugin looks for it in Shelfarr. If it is not there, approvers are asked for
  help before it is sent again. Check Shelfarr before choosing **Retry**.
- **Retry.** This orders a failed book again. With an administrator's token that
  has the optional `requests:admin` scope, it continues the existing request
  instead, which skips the release that failed. Requests that wait for a choice
  or a purchase need that scope, or can be handled in Shelfarr. The plugin
  never changes a request that was made outside Silo.
- **Cancel.** Canceling in Silo stops tracking and leaves any existing Shelfarr
  order in place. Only the [Request books page](#request-books-page) cancels in
  Shelfarr as well.

### Rules and more servers

Rules send specific titles elsewhere, such as anime to a separate Sonarr or
family movies to another folder. Manage rules in Silo under **Settings >
Requests**, where you can set their order, choose what they match (genre,
language, rating, requester, and more), and test them against a title.
Separately for Standard and 4K, each rule can set:

- **A server.** Either a main server or one added under **More Radarr servers**
  or **More Sonarr servers**. Extra servers receive only what a rule sends them.
- **Settings on that server.** Quality profile, root folder, tags, and minimum
  availability (movies) or series type (series). Any setting you leave unset
  stays as configured on the server, including its anime overrides.
- **No 4K copy.** 4K is not offered for matching titles.

For each version, the first matching rule that chooses a server or "No 4K copy"
decides. If no rule decides, the title goes to the main server. If there is no
main Standard server, people can request only titles that a rule sends to a
Standard server.

- The plugin saves the choice with the request. Approving a request or trying it
  again re-evaluates the current rules, but only for a version that has not been
  sent yet, whose title was removed from its server, or whose server is no longer
  configured. Any other version stays on its server, even after a failed
  download, so two servers never look for the same title. To move it, delete the
  title from the old server before trying again.
- Silo keeps your rules if you uninstall the plugin, but not its servers. After
  adding extra servers again, choose them again in the rules that used them.
- If a rule names a server that was removed or belongs to the other version, or
  a quality profile that does not fit, the plugin sends nothing and notifies
  approvers. It never falls back to another server.
- Rules do not check your other servers for existing titles. If a series is
  already in one Sonarr and a rule now chooses another, new seasons go to the
  second server.
- Requesters never see server or rule names.

### When something is deleted

| What happened | Request status | What the plugin does |
| --- | --- | --- |
| The file was deleted | Removed. Can be requested again | A new request monitors the title and searches |
| The title was deleted from Radarr or Sonarr before it arrived | Removed before arrival | Stops. Approvers can try again |
| Both the file and the title were deleted | Removed. Can be requested again | A new request adds the title again |
| The title was deleted, but the file was kept | Still available | Nothing |
| The Standard file is gone, but a 4K file is in the library | Only in 4K. Standard can be requested again | Nothing until someone requests it |
| Only the 4K version or one season was deleted | Only that part changes | Same as above, for that part |
| Radarr or Sonarr is not responding | No change | Waits and checks again |

The plugin never re-requests deleted titles on its own. If a server address in
settings is changed to a different server that does not have the title, the
request notifies approvers and sends nothing.

If monitoring for a requested season is turned off in Sonarr, the plugin turns
it back on once, in case another change undid it. If it is turned off again, the
plugin leaves it off, and an administrator can try again.

### What it does not do yet

- It does not take over requests made with Silo's built-in system or another
  plugin.
- It does not take over the servers and routing rules of Silo's built-in system.

## Fulfill requests for Silo's built-in system

In this mode, the plugin fulfills Silo movie and series requests against one or
more Sonarr or Radarr instances. It implements the `request_router.v1`
capability from the Silo plugin SDK, letting Silo route an approved request to
the right instance (HD vs. 4K, anime overrides, and per-instance root folder,
quality profile, and tags) and trigger the add and search.

This mode is stateless and stores nothing. Silo supplies all credentials and
per-connection configuration (service endpoint, API key, root folder, quality
profile, tags, default/4K/anime flags, etc.) on every call.

### Season requests

The plugin declares `supports_seasons`, so Silo can send it a series request
that names seasons, including a request for the seasons a series in the
library is missing.

Silo uses TMDB season numbers. Sonarr sometimes splits one TMDB season
across several seasons or groups several into one.

When Silo supplies a first air date and episode count, the plugin looks for
the premiere on that date, then the following day, then the previous day
if that episode starts a Sonarr season. Without a match or both pieces of
information, it uses the season number. Specials always use season 0.

Starting at the premiere, the plugin counts the requested number of
regular episodes in air date order. It uses a season search when the
request covers a full Sonarr season. For part of a season, it monitors
only the matched episodes and searches for those still missing. For
example, if a 60-episode request spans three Sonarr seasons of 24 episodes,
the plugin selects the first two seasons and the first 12 episodes of
the third. People still request seasons in Silo.

- For a new series, the plugin leaves future seasons unmonitored. When
  matching by date, it waits up to 20 seconds for Sonarr to finish adding
  the series before it sets monitoring and runs any searches.
- If Sonarr is still adding the series and no target succeeded, Silo can
  retry the submission. When another quality already succeeded, an admin
  may need to retry the failed quality.
- Existing series keep their other monitoring settings. The plugin skips
  searches for complete seasons and honors the connection's search setting.
- Only the selected seasons and episodes count toward progress and completion.
  If Sonarr later lists a missing, aired episode that it isn't monitoring,
  the plugin flags the target for an admin to retry.

The connection's Monitor policy applies only to whole-series requests. Radarr
ignores seasons.

### Download progress

The plugin declares `reports_download_progress` and reports how far a
request's downloads are while they sit in the Sonarr or Radarr queue: a phase
(waiting, downloading, paused, stalled, importing, or import blocked), the
size and bytes left, and the latest estimated completion time. It reads the
same queue the plugin already checks for the request's status, so it needs no
settings.

- A season pack counts once, although Sonarr lists it under every episode.
- A season request counts only downloads for the selected seasons and episodes.
- While any of a request's downloads has no known size yet, the size and bytes
  left are reported as 0, so Silo shows no percentage rather than an
  overstated one.
- While any of a request's downloads has failed, no progress is reported for
  it.

### Failed downloads

When Sonarr or Radarr reports one of a request's downloads as failed, the
plugin reads the service's Redownload Failed setting (Settings > Download
Clients > Failed Download Handling) to decide what Silo should do.

- With it on, the default, the service blocklists the release and searches
  for another, so the request stays in progress, with a message that the
  download failed and the service is looking for another release.
- With it off, nothing fetches the title again, so the plugin reports that
  server's part of the request as failed, with the reason. Silo marks the
  request failed, and an admin can retry it.
- When the setting cannot be read, the plugin treats it as on, so a
  transient error never fails a request.

The setting is read only while a request has a failed download, so other
status checks cost no extra call. A season request only considers failures
for the selected seasons and episodes.

### Metadata language (Sonarr v5)

Sonarr v5 keeps a metadata language for each series and fetches its titles
and descriptions in that language. A Sonarr connection's Metadata language
picks the language for the series the plugin adds, and a route can override
it.

- Without a choice, a new series gets Sonarr's own preferred metadata
  language (Settings > Metadata Source). Sonarr v5 would otherwise add it in
  English.
- The admin form lists Sonarr's preferred language first and fills an empty
  choice with it.
- If Sonarr's preferred language cannot be read, the add fails and Silo
  retries it, rather than adding the series in English.
- A series Sonarr already has keeps its language.
- Sonarr v4 has no per-series language: the setting offers no choices there
  and the plugin sends none.

## Build

```sh
make build
```

This produces a `plugin` binary. Use `make build-all` to cross-compile the
release matrix (linux/amd64, linux/arm64, darwin/arm64, freebsd/amd64,
freebsd/arm64) into `dist/`.

## Community maintenance

This is an approved community plugin maintained in the
[`Silo-Community`](https://github.com/Silo-Community) organization. Use
[GitHub Issues](https://github.com/Silo-Community/silo-plugins-requests-arr/issues)
for support and bug reports. Security reports should follow
[`SECURITY.md`](SECURITY.md).

The plugin consumes the published
[`silo-plugin-sdk`](https://github.com/Silo-Server/silo-plugin-sdk); CI rejects
machine-local SDK replacement directives.

## Releases

Releases are signed with GitHub artifact attestations. [CONTRIBUTING.md](CONTRIBUTING.md#release)
describes how maintainers cut a release and how to verify a downloaded binary.

## License

Licensed under AGPL-3.0. See [`LICENSE`](LICENSE).

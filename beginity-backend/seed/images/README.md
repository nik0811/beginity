# Seed photographic image pool

Ready WebP variants for the live seed load. This folder does not upload to SeaweedFS.

## Layout

```
seed/images/manifest.json
seed/images/<id>/s512.webp
seed/images/<id>/s128.webp
seed/images/<id>/w1600.webp
seed/images/<id>/w800.webp
seed/images/<id>/w320.webp
seed/images/src/          # original generated JPEGs
```

Each `id` is a UUID for `media.assets.id` and `media_items.id`.

## S3 keys

Upload each variant to:

```
img/<id>/<variant>.webp
```

Examples:

- avatar: `img/<id>/s512.webp`, `img/<id>/s128.webp`
- banner: `img/<id>/w1600.webp`, `img/<id>/w800.webp`
- post, cover: `img/<id>/w1600.webp`, `img/<id>/w800.webp`, `img/<id>/w320.webp`
- logo: `img/<id>/s512.webp`, `img/<id>/s128.webp`, plus `w1600`/`w800`/`w320`

Public URLs follow `https://api.beginity.com/v1/img/<id>/<variant>.webp`.

## Variants

Processing matches `internal/media/process.go`:

| Manifest kind | Media kind | Variants |
| --- | --- | --- |
| avatars | avatar | square `s512`, `s128` |
| banners | banner | `w1600`, `w800` |
| posts, covers | image | `w1600`, `w800`, `w320` |
| logos | image | square `s512`, `s128`, plus `w1600`, `w800`, `w320` |

Rebuild from `src/` with:

```
cd beginity-backend
go run ./seed/images/process.go
```

Requires ffmpeg with the `libwebp` encoder (`ffmpeg-full` on Homebrew).

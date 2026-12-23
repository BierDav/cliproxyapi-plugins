# Google Maps

`cliproxyapi-maps.so` is the MCP server `maps`: it answers questions about
places from Google Maps. The host's MCP gateway serves it, so agents call
`maps__search_places` through `/mcp` with their client API key.

It calls Google's
[Maps Experience agent tools](https://developers.google.com/maps/ai/maps-experience-agent-tools),
the Google Maps service for AI assistants, with your own API key.

It needs a CLIProxyAPI host with the fork patch "plugin-mcp"
(BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin servers").

## Tool

`search_places` takes a `query` and optionally `latitude` and `longitude` to
search around, and the `language` of the answer. It returns `answer`,
`attribution` ("Google Maps") and up to 5 `sources` (`title`, `url`,
`place_id`, `location`); `[0]` in the answer cites the first source. It is read-only: it
opens no app and starts no navigation, and it knows no distances, routes,
traffic or driving times.

## Setup

1. In a Google Cloud project with billing, enable **Maps Experience agent
   tools**.
2. Create an API key that is restricted to that API.
3. Under **Quotas**, set the daily limit of this API's place searches
   (`search_text`) to 300, and those of its other functions to 0.
4. Set the key as `api_key` in the plugin's settings.

## Cost

Google includes 10,000 of these requests a month for each billing account and
charges for more. The plugin doesn't count its requests: the daily limit is
what keeps you below that, with at most 9,300 in 31 days. Google enforces it
for the whole project, also when the key leaks or the host restarts.

Use of the same API in another project on the billing account counts towards
the same free amount. The plugin never asks for more than 5 places or for
extended details, which Google bills at a higher rate.

## Google's terms

- Show the sources directly after the answer, as links attributed to Google
  Maps. An answer without sources is an error here.
- Don't use the tool with a model whose provider trains on its input, such as
  one on the Gemini API's free tier. The plugin can't see which model asks.
- Before you draw the places on a map that is not Google's, check that your
  Google Maps Platform terms allow it.
- An app that speaks the answer must also tell the user that it can include
  information from Google Maps, and show the sources on a screen. See Google's
  [attribution requirements](https://developers.google.com/maps/ai/maps-experience-agent-tools/attribution).

With full request logging on, the host records `/mcp` calls, which include the
query and coordinates.

## Build

```sh
make -C maps test
make -C maps build    # maps/dist/cliproxyapi-maps.so
```

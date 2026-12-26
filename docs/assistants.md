# Google Home and Siri

`loxone-mcp assist` is an HTTP server that lets phone assistants control the home. It runs next to `loxone-mcp serve` as its own process, with its own connection and token on the Miniserver, and offers:

- the fulfillment and the OAuth server of a private Google Home cloud-to-cloud integration, for "Hey Google" and the Google Home app;
- a command API for Siri Shortcuts, for "Hey Siri, <name of the shortcut>".

Every change goes through the same write path as an agent's: the same allowlist, `deny_options`, ranges and audit record ([safety](safety.md)). The audit record's `client` is `google-home:<email>` or `siri:<email>`.

## Who gets in

People sign in with Google; only the addresses in `sign_in.emails` are accepted, and only when Google vouches for the address (gmail.com, or the account's own Workspace domain). Removing an address and restarting ends its access at once, whatever tokens it holds.

Issued tokens are random strings; `grants.json` in the state directory holds only their hashes. Google's access tokens last one hour, its refresh tokens and the Siri keys until they are revoked. Unlinking in the Google Home app, or at `<public_url>/siri`, revokes that person's Google tokens. The tokens of an address that is no longer listed are deleted at the next start.

`assist` has its own token on the Miniserver. To revoke it, stop the server and run `LOXONE_STATE_DIR=<its state directory> loxone-mcp logout`.

## Configuration

`assist.yaml` ([example](../examples/assist.yaml)) in the configuration directory, or the file in `LOXONE_ASSIST_CONFIG`; the Miniserver settings are the same environment variables as for `serve` ([configuration](configuration.md)). The state directory defaults to `loxone-mcp-assist`, because two processes cannot share one.

The server speaks plain HTTP on `listen`. Put a TLS proxy for `public_url` in front and pass it only the paths `/`, `/siri`, `/siri/*`, `/signin/callback`, `/oauth/*` and `/google/fulfillment`.

## Google Home

1. In the Google Cloud project of the sign-in client, add the redirect URI `<public_url>/signin/callback`. While its consent screen is in testing, every person has to be a test user.
2. In the [Google Home Developer Console](https://console.home.google.com), create a project and a cloud-to-cloud integration in it. Enter the client id and secret of the `google_home` block, the authorization URL `<public_url>/oauth/authorize`, the token URL `<public_url>/oauth/token` and the fulfillment URL `<public_url>/google/fulfillment`. No scopes are needed.
3. In the Google Home app of a member of that project: add a device, works with Google, and choose the integration, shown with the prefix `[test]`.

The integration stays in testing; it is not submitted for certification.

What Google Home gets: writable lights (on and off), blinds (position, slats, stop), room climate (a temperature, held for 240 minutes like the `temperature` action of `set_climate`), switches, and option devices tagged `ventilation` as a fan with the allowed speeds. `google_home: false` in the overlay keeps a device out. Smoke alarms, the intercom and read-only devices are never offered. After a change of devices or names say "Hey Google, sync my devices".

State changes made elsewhere are not pushed to Google (no Report State); the app asks for the state when it is opened. A thermostat cannot be switched off or to another mode; the controller chooses between heating and cooling.

An answer waits up to 4 seconds for the Miniserver; a command that takes longer, or that the Miniserver took without publishing a new state, is reported as pending. It still runs to its end, also when the server is stopped (up to 15 seconds).

## Siri Shortcuts

Each person opens `<public_url>/siri`, signs in and creates a key, which is shown once. The same page revokes all keys of that person and unlinks their Google Home. A shortcut is one action, *Get Contents of URL*:

- URL `<public_url>/siri/lights`, `/siri/blinds`, `/siri/climate` or `/siri/device`; method `POST`; header `Authorization: Bearer <key>`;
- a JSON body with the arguments of the tool of that name (`set_lights`, `set_blinds`, `set_climate`, `set_device`; see [tools](tools.md)), for example `{"target": "all", "action": "off"}` or `{"target": "bedroom", "action": "close"}`.

The name of the shortcut is what one says to Siri. The answer is one sentence of plain text, which the shortcut can show or speak. Anyone who has the key can control the home, so a shortcut with a key in it must not be shared.

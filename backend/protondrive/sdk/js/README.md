# Proton Drive SDK bundle

`../bundle.js` is the [Proton Drive SDK](https://github.com/ProtonDriveApps/sdk)
together with the code in this directory, which connects it to Go. To update it
change the version in `package.json` and in `Version` in `../sdk.go`, then run:

```console
npm install --ignore-scripts
npm run build
```

- `bridge.js` has the functions Go calls.
- `cache.js` stores the metadata and keys the SDK wants to cache.
- `host.js` implements the web APIs the SDK needs with functions of Go.
- `crypto.js` and `alias` replace `@protontech/crypto`. It is GPL licensed, so it
  must not be bundled, and no code may be copied from it.

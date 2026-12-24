// Implements the part of the CryptoProxy of @protontech/crypto that the SDK
// uses with OpenPGP in Go.
//
// Keys stay in Go and are represented by a Key, which holds a reference that
// is released when the Key is garbage collected.
import { call, callSync } from "./host.js";

const release = new FinalizationRegistry((id) => callSync("keyFree", id));

export class Key {
    constructor(id) {
        this.id = id;
        release.register(this, id);
    }
    toJSON() {
        return this.id;
    }
}

const list = (value) => (value === undefined ? [] : Array.isArray(value) ? value : [value]);

const run = async (op, { encryptionKeys, decryptionKeys, signingKeys, verificationKeys, sessionKeys, ...options }) =>
    call(op, {
        ...options,
        encryptionKeys: list(encryptionKeys),
        decryptionKeys: list(decryptionKeys),
        signingKeys: list(signingKeys),
        verificationKeys: list(verificationKeys),
        sessionKeys: list(sessionKeys),
    });

async function verified(op, options) {
    const { errors, ...result } = await run(op, options);
    const verificationErrors = errors?.map((message) => new Error(message));
    return { ...result, errors: verificationErrors, verificationErrors };
}

export const cryptoProxy = {
    generateSessionKey: ({ recipientKeys, config }) =>
        run("generateSessionKey", { encryptionKeys: recipientKeys, config }),
    encryptSessionKey: (options) => run("encryptSessionKey", options),
    decryptSessionKey: (options) => run("decryptSessionKey", options),
    generateKey: async ({ userIDs, config }) => new Key(await call("generateKey", { name: userIDs[0].name, config })),
    exportPrivateKey: ({ privateKey, passphrase }) => call("exportPrivateKey", { key: privateKey, passphrase }),
    importPrivateKey: async (options) => new Key(await call("importPrivateKey", options)),
    encryptMessage: (options) => run("encryptMessage", options),
    decryptMessage: (options) => verified("decryptMessage", options),
    signMessage: (options) => run("signMessage", options),
    verifyMessage: (options) => verified("verifyMessage", options),
};

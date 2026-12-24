// The API of the SDK as rclone uses it. Go calls the functions in methods
// through __call and gets the result through the host operation reply.
import { call, callSync } from "./host.js";
import { NullCache, OpenPGPCryptoWithCryptoProxy, ProtonDriveClient } from "@protontech/drive-sdk";
import { Cache } from "./cache.js";
import { cryptoProxy, Key } from "./crypto.js";

const NODE_CACHE_SIZE = 100_000;
const KEY_CACHE_SIZE = 5_000;
const READ_SIZE = 4 * 1024 * 1024;
const CODE_ALREADY_EXISTS = 2500;

let client;
let nodeCache;
let debug = false;

const errorText = (error) => (error === undefined ? "" : `: ${error?.message ?? error}`);

const telemetry = {
    getLogger: (name) => ({
        debug: (message) => debug && callSync("log", "debug", `${name}: ${message}`),
        info: (message) => debug && callSync("log", "debug", `${name}: ${message}`),
        warn: (message) => callSync("log", "info", `${name}: ${message}`),
        error: (message, error) => callSync("log", "info", `${name}: ${message}${errorText(error)}`),
    }),
    recordMetric() {},
};

const httpClient = {
    fetchJson: fetch,
    fetchBlob: fetch,
};

async function fetch({ url, method, headers, json, body, timeoutMs, signal }) {
    const { data, ...response } = await call(
        "fetch",
        {
            url,
            method,
            headers: Object.fromEntries(headers),
            timeoutMs,
            body: json === undefined ? undefined : new TextEncoder().encode(JSON.stringify(json)),
            form: body?.fields,
        },
        signal,
    );
    return new Response(data, response);
}

const convertAddress = (address) => ({
    ...address,
    keys: address.keys.map(({ id, key }) => ({ id, key: new Key(key) })),
});

const account = {
    getOwnPrimaryAddress: async () => (await account.getOwnAddresses())[0],
    getOwnAddresses: async () => (await call("addresses")).map(convertAddress),
    getOwnAddress: async (emailOrID) => {
        const addresses = await account.getOwnAddresses();
        const address = addresses.find((a) => a.email === emailOrID || a.addressId === emailOrID);
        if (!address) {
            throw new Error(`Address ${emailOrID} not found`);
        }
        return address;
    },
    hasProtonAccount: async (email) => (await account.getPublicKeys(email)).length > 0,
    getPublicKeys: async (email, refresh = false) =>
        (await call("publicKeys", { email, refresh })).map((id) => new Key(id)),
};

function describe(node) {
    const revision = node.activeRevision;
    return {
        uid: node.uid,
        parentUid: node.parentUid,
        name: node.name.ok ? node.name.value : (node.name.error.name ?? ""),
        error: node.name.ok || node.name.error.error ? undefined : node.name.error.message,
        type: node.type,
        mediaType: node.mediaType,
        modified: revision?.claimedModificationTime ?? node.folder?.claimedModificationTime ?? node.modificationTime,
        size: revision?.claimedSize,
        storageSize: revision?.storageSize ?? node.totalStorageSize,
        sha1: revision?.claimedDigests?.sha1,
    };
}

// single returns the result of an operation on one node.
async function single(results) {
    for await (const result of results) {
        if (!result.ok) {
            throw result.error;
        }
        return result;
    }
}

async function download({ uid, stream, offset, length }, signal) {
    const downloader = await client.getFileDownloader(uid, signal);
    const write = (data) => call("write", { stream, data }, signal);

    if (offset > 0 || length >= 0) {
        let seekable;
        try {
            seekable = downloader.getSeekableStream();
        } catch {
            // Old files lack the block sizes needed for seeking
        }
        if (seekable) {
            await seekable.seek(offset);
            while (length !== 0) {
                const { value } = await seekable.read(length < 0 ? READ_SIZE : Math.min(length, READ_SIZE));
                if (value.length === 0) {
                    break;
                }
                await write(value);
                length -= length < 0 ? 0 : value.length;
            }
            return;
        }
    }

    let skip = offset;
    const controller = downloader.downloadToStream(
        new WritableStream({
            async write(chunk) {
                const data = chunk.subarray(Math.min(skip, chunk.length));
                skip -= chunk.length - data.length;
                if (data.length > 0) {
                    await write(data);
                }
            },
        }),
    );
    try {
        await controller.completion();
    } catch (error) {
        if (!controller.isDownloadCompleteWithSignatureIssues()) {
            throw error;
        }
        callSync("log", "notice", `${uid}: ${error.message}`);
    }
}

// forget makes the SDK get a node from the server. Its cache can be 30 seconds
// behind, which isn't good enough to decide how to change something.
const forget = (uid) => nodeCache.removeEntities([`node-${uid}`]);

const methods = {
    async init({ clientUid, cacheNodes, debug: enableDebug }) {
        debug = enableDebug;
        nodeCache = cacheNodes ? new Cache(NODE_CACHE_SIZE) : new NullCache();
        client = new ProtonDriveClient({
            httpClient,
            account,
            telemetry,
            entitiesCache: nodeCache,
            cryptoCache: new Cache(KEY_CACHE_SIZE),
            openPGPCryptoModule: new OpenPGPCryptoWithCryptoProxy(cryptoProxy),
            // Only used for sharing by link
            srpModule: {},
            config: { clientUid },
            featureFlagProvider: { isEnabled: async (flag) => flag === "DriveSmallFileUpload" },
            latestEventIdProvider: { getLatestEventId: async () => null },
        });
    },

    root: async () => describe(await client.getMyFilesRootFolder()),

    // subscribe makes the SDK keep its cache up to date.
    subscribe: async ({ uid }) => {
        const { treeEventScopeId } = await client.getNode(uid);
        await client.subscribeToTreeEvents(treeEventScopeId, async () => {});
    },

    get: async ({ uid }) => {
        await forget(uid);
        return describe(await client.getNode(uid));
    },

    async list({ uid }, signal) {
        const nodes = [];
        for await (const node of client.iterateFolderChildren(uid, undefined, signal)) {
            nodes.push(describe(node));
        }
        return nodes;
    },

    async isEmpty({ uid }, signal) {
        for await (const _ of client.iterateFolderChildrenNodeUids(uid, undefined, signal)) {
            return false;
        }
        return true;
    },

    isNameAvailable: async ({ parentUid, name }) =>
        (await client.getAvailableName(parentUid, name, "folder")) === name,

    createFolder: async ({ parentUid, name }) => describe(await client.createFolder(parentUid, name)),
    copy: async ({ uid, parentUid, name }) => (await single(client.copyNodes([{ uid, name }], parentUid))).newUid,
    trash: async ({ uid }) => void (await single(client.trashNodes([uid]))),
    emptyTrash: () => client.emptyTrash(),

    // move gives a node another folder and name. This takes two requests if
    // both change. If the second fails it undoes the first.
    async move({ uid, parentUid, name }) {
        await forget(uid);
        const old = describe(await client.getNode(uid));
        const rename = (to) => client.renameNode(uid, to);
        const moveTo = (to) => single(client.moveNodes([uid], to));
        const steps = [];
        if (old.name !== name) {
            steps.push({ run: () => rename(name), undo: () => rename(old.name) });
        }
        if (old.parentUid !== parentUid) {
            steps.push({ run: () => moveTo(parentUid), undo: () => moveTo(old.parentUid) });
        }
        try {
            await steps[0]?.run();
        } catch (error) {
            if (steps.length < 2 || error.code !== CODE_ALREADY_EXISTS) {
                throw error;
            }
            // The old folder has something called name but the new folder
            // may not have anything with the old name
            steps.reverse();
            await steps[0].run();
        }
        try {
            await steps[1]?.run();
        } catch (error) {
            try {
                await steps[0].undo();
            } catch (undoError) {
                callSync("log", "notice", `Failed to undo move of "${old.name}"${errorText(undoError)}`);
            }
            throw error;
        }
        return { ...old, parentUid, name };
    },

    // download writes the content from offset to the Go stream. length is
    // negative to read to the end.
    async download({ uid, stream, offset, length }, callSignal) {
        // A seekable stream only gives up its place in the download queue
        // when aborted or read to the end, so abort whatever happens.
        const abort = new AbortController();
        const { signal } = abort;
        callSignal.addEventListener("abort", () => abort.abort());
        try {
            await download({ uid, stream, offset, length }, signal);
        } finally {
            abort.abort();
        }
    },

    // upload reads the content from the Go stream. It makes a new revision
    // if uid is set, otherwise a new file.
    async upload({ uid, parentUid, name, stream, mediaType, size, modified, replaceDraft }, signal) {
        const metadata = {
            mediaType,
            expectedSize: size < 0 ? null : size,
            modificationTime: new Date(modified),
            overrideExistingDraftByOtherClient: replaceDraft,
        };
        if (uid) {
            await forget(uid);
        }
        const uploader = uid
            ? await client.getFileRevisionUploader(uid, metadata, signal)
            : await client.getFileUploader(parentUid, name, metadata, signal);
        let remaining = size;
        const source = new ReadableStream(
            {
                async pull(controller) {
                    // Reads at least one byte to notice the end of the stream
                    const readSize = size < 0 ? READ_SIZE : Math.min(Math.max(remaining, 1), READ_SIZE);
                    const data = await call("read", { stream, size: readSize }, signal);
                    remaining -= data.length;
                    if (data.length === 0) {
                        controller.close();
                    } else {
                        controller.enqueue(data);
                    }
                },
            },
            { highWaterMark: 0 },
        );
        const controller = await uploader.uploadFromStream(source, []);
        return (await controller.completion()).nodeUid;
    },
};

function describeError(error) {
    const messages = [];
    for (let e = error; e !== undefined && e !== null && messages.length < 5; e = Array.isArray(e.cause) ? e.cause[0] : e.cause) {
        const message = String(e.message ?? e);
        if (!messages.some((m) => m.includes(message))) {
            messages.push(message);
        }
    }
    return {
        name: error?.name,
        message: messages.join(": "),
        code: typeof error?.code === "number" ? error.code : undefined,
        statusCode: error?.statusCode,
        isDraft: error?.isUnfinishedUpload,
    };
}

const controllers = new Map();

globalThis.__call = async (id, method, json) => {
    const controller = new AbortController();
    controllers.set(id, controller);
    try {
        const result = await methods[method](JSON.parse(json), controller.signal);
        callSync("reply", id, "", JSON.stringify(result) ?? "null");
    } catch (error) {
        callSync("reply", id, JSON.stringify(describeError(error)), "null");
    } finally {
        controllers.delete(id);
    }
};

globalThis.__abort = (id) => controllers.get(id)?.abort();

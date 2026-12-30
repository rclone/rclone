// Cache stores entries for the SDK, which decides what is out of date. It
// drops the oldest entries when there are more than limit.
//
// MemoryCache of the SDK has no limit, and gets slow with many entries.
export class Cache {
    #limit;
    #entries = new Map();
    #tags = new Map();

    constructor(limit) {
        this.#limit = limit;
    }

    async clear() {
        this.#entries.clear();
        this.#tags.clear();
    }

    async setEntity(key, value, tags = []) {
        this.#remove(key);
        this.#entries.set(key, { value, tags });
        for (const tag of tags) {
            if (!this.#tags.has(tag)) {
                this.#tags.set(tag, new Set());
            }
            this.#tags.get(tag).add(key);
        }
        if (this.#entries.size > this.#limit) {
            this.#remove(this.#entries.keys().next().value);
        }
    }

    async getEntity(key) {
        const entry = this.#entries.get(key);
        if (!entry) {
            throw new Error("Entity not found");
        }
        return entry.value;
    }

    async *iterateEntities(keys) {
        for (const key of keys) {
            const entry = this.#entries.get(key);
            yield entry ? { key, ok: true, value: entry.value } : { key, ok: false, error: "Entity not found" };
        }
    }

    async *iterateEntitiesByTag(tag) {
        yield* this.iterateEntities([...(this.#tags.get(tag) ?? [])]);
    }

    async removeEntities(keys) {
        for (const key of keys) {
            this.#remove(key);
        }
    }

    #remove(key) {
        for (const tag of this.#entries.get(key)?.tags ?? []) {
            const keys = this.#tags.get(tag);
            keys.delete(key);
            if (keys.size === 0) {
                this.#tags.delete(tag);
            }
        }
        this.#entries.delete(key);
    }
}

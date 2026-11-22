export interface Receipt {
  number: number;
  etag: string;
  checksum: string;
  size: number;
}

export interface TransferRecord {
  id: string;
  name: string;
  size: number;
  lastModified: number;
  addedAt: number;
  createdAt?: string;
  expiresAt?: string;
  partSize?: number;
  receipts: Receipt[];
  completed: boolean;
  url?: string;
}

export class StorageError extends Error {
  constructor() {
    super("Browser storage is unavailable or full. Allow this site's storage and free some space, then reload. Transfers are stopped to protect your recovery history.");
    this.name = "StorageError";
  }
}

let database: IDBDatabase;

export async function openHistory(): Promise<TransferRecord[]> {
  if (!globalThis.indexedDB) throw new StorageError();
  let resolve!: (value: IDBDatabase) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<IDBDatabase>((done, fail) => { resolve = done; reject = fail; });
  let request: IDBOpenDBRequest;
  try {
    request = indexedDB.open("send-transfers", 1);
  } catch {
    throw new StorageError();
  }
  request.onupgradeneeded = () => {
    request.result.createObjectStore("transfers", { keyPath: "id" });
  };
  request.onerror = () => reject(new StorageError());
  request.onblocked = () => reject(new Error("Another tab is blocking browser storage. Close other Send tabs, then reload."));
  request.onsuccess = () => {
    request.result.onversionchange = () => request.result.close();
    resolve(request.result);
  };
  database = await promise;
  return transact<TransferRecord[]>("readonly", store => store.getAll());
}

function transact<T>(mode: IDBTransactionMode, operation: (store: IDBObjectStore) => IDBRequest): Promise<T> {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail; });
  try {
    const transaction = database.transaction("transfers", mode);
    const request = operation(transaction.objectStore("transfers"));
    transaction.oncomplete = () => resolve(request.result as T);
    transaction.onerror = () => reject(new StorageError());
    transaction.onabort = () => reject(new StorageError());
  } catch {
    reject(new StorageError());
  }
  return promise;
}

export function saveRecord(record: TransferRecord): Promise<void> {
  return transact<void>("readwrite", store => store.put(record));
}

export function loadRecord(id: string): Promise<TransferRecord | undefined> {
  return transact<TransferRecord | undefined>("readonly", store => store.get(id));
}

export function removeRecord(id: string): Promise<void> {
  return transact<void>("readwrite", store => store.delete(id));
}

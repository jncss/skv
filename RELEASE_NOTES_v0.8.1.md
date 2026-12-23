# Release Notes - v0.8.1

This release fixes several bugs that could lose data in normal use. **All users should upgrade.**
There are no breaking API changes and the format of the records is the same.

## Before upgrading

Versions up to v0.8.0 could hide keys after reopening a database. The values are still in
the file unless it was compacted afterwards, so:

1. Do not run `Compact` or `CloseWithCompact` with an old version.
2. Copy the `.skv` file, and the `.skv.wal` file if there is one.
3. Run `skv audit mydb.skv` (or call `skv.AuditFile`) before writing with v0.8.1.

`audit` lists two kinds of keys:

- **Hidden**: v0.8.1 makes them visible again just by opening the file. In most cases this is
  data that was lost. However, if the key was updated in a transaction, or restored from a
  backup, and deleted later, it is an old value that should be deleted again. The file does not
  have enough information to tell these cases apart.
- **More than one active value**: v0.8.1 uses the last one in the file, like previous versions,
  which is not always the newest. The others are kept until the key is modified or deleted, or
  the database is compacted.

Encrypted databases that were compacted with an old version are **not encrypted any more**:
they fail to open with the password, but open without it. To encrypt them again, copy their
content to a new encrypted database and delete the old file. If records were added with the
password after compacting, or with `PutStream` / `UpdateStream`, the file mixes encrypted and
plain records and has to be repaired by hand.

## Changes

### Fixed
- **Keys lost after reopening**: an updated record stored in reused space before its old copy was not found after reopening the file. Affected keys are visible again when opening the file with this version
- **Failed `PutStream` / `UpdateStream`** could truncate the file and destroy other records
- **Transactions**: `Update` left the old record active, a failed `Commit` was applied partially, and the WAL was replayed over newer data
- **Crash recovery**: pending deletes were ignored, and an incomplete record prevented opening the file
- **`Restore`** left the old records of overwritten keys active, so deleted keys could reappear
- **`Backup`** corrupted keys that are not valid UTF-8 (now stored in `key_b64`). `Backup`, `RebuildIndex` and `KeysString` are now safe for concurrent use
- Reusing free space with encryption or compression could panic or overwrite the next record
- **`Compact`, `PutStream` and `UpdateStream`** wrote plain text to encrypted databases, which could not be opened again. `GetStream` now decodes encrypted and compressed values
- The WAL contained keys and values in plain text
- Transactions, `PutBatch`, `Restore`, streams and `Clear` now update the indexes
- `PutBatch` and `Restore` are now atomic
- Opening a plain file with AES returns an error instead of panicking
- `OpenWithOptions` no longer modifies the given options

### Added
- `AuditFile` and `skv audit`: list the keys affected by these bugs, without modifying the file

### Changed
- Updates write the new record before erasing the old one, so the file temporarily needs room for both
- `Compact` keeps the compression of the records
- After a write error that cannot be rolled back, writes fail until the database is reopened

## Known limitations

- A wrong password is not detected, and the AES mode is not authenticated. This requires a
  format change and is planned for the next version.
- Opening the same file twice is not prevented.

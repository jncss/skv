# Release Notes - v0.9.0

This version completes the review for v1.0: encryption, locking and cursors.

## Upgrading

- If you are upgrading from v0.8.0 or earlier, read first [the notes of v0.8.1](RELEASE_NOTES_v0.8.1.md).
- **Encrypted databases**: they open as before, but should be moved to the new encryption with
  `skv copy` or `CopyTo`. See [ENCRYPTION.md](ENCRYPTION.md#databases-from-v08-and-earlier).
- **New encrypted databases cannot be opened with earlier versions.** Do not open them with one:
  they do not check the version and could damage the file.
- **Opening a database twice is now an error** (`ErrLocked`). Share one `*SKV` between goroutines,
  and close the program before using `skv` on its database.

## Changes

### Added
- **AES-256-GCM encryption** with a key derived from the password (PBKDF2) for new databases. Databases encrypted by earlier versions keep working with their original encryption
- A wrong password is detected: `ErrWrongPassword`, `ErrEncrypted`
- `CopyTo` and `skv copy`: copy to a new database with another password, encryption or compression
- `RecoverFile`: recover records from damaged files. Used by `skv recover`, which corrupted compressed records, and by the web editor, which did not check the CRC
- A database can only be open once: `ErrLocked`
- LICENSE file and automated tests on Linux, Windows and macOS

### Changed
- Files created by a newer version of SKV are rejected
- `Restore` returns an error if the password of the backup is different, instead of storing unreadable data
- Compression has no effect together with AES encryption
- Generated files, binaries and example data are no longer in the repository

### Fixed
- `Cursor.Value` and `Cursor.Seek` in index cursors
- `PrefixCursor` and `PrefixIndexCursor` returned keys without the prefix, and failed with some non-ASCII prefixes
- Reverse cursors started again after reaching the end

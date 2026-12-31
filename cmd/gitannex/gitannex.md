Rclone's `gitannex` subcommand enables [git-annex] to store and retrieve content
from an rclone remote. It is meant to be run by git-annex, not directly by
users.

[git-annex]: https://git-annex.branchable.com/

### Installation on Linux

1. Skip this step if your version of git-annex is [10.20240430] or newer.
   Otherwise, you must create a symlink somewhere on your PATH with a particular
   name. This symlink helps git-annex tell rclone it wants to run the "gitannex"
   subcommand.

   Create the helper symlink in "$HOME/bin":

   ```console
   ln -s "$(realpath rclone)" "$HOME/bin/git-annex-remote-rclone-builtin"

   Verify the new symlink is on your PATH:

   ```console
   which git-annex-remote-rclone-builtin
   ```

   [10.20240430]: https://git-annex.branchable.com/news/version_10.20240430/

2. Add a new remote to your git-annex repo. This new remote will connect
   git-annex with the `rclone gitannex` subcommand.

   Start by asking git-annex to describe the remote's available configuration
   parameters.

   If you skipped step 1:

   ```console
   git annex initremote MyRemote type=rclone --whatelse
   ```

   If you created a symlink in step 1:

   ```console
   git annex initremote MyRemote type=external externaltype=rclone-builtin --whatelse
    ```

   > **NOTE**: If you're porting an existing [git-annex-remote-rclone] remote to
   > use `rclone gitannex`, you can probably reuse the configuration parameters
   > verbatim without renaming them. Check parameter synonyms with `--whatelse`
   > as shown above.
   >
   > [git-annex-remote-rclone]: https://github.com/git-annex-remote-rclone/git-annex-remote-rclone

   The following example creates a new git-annex remote named "MyRemote" that
   will use the rclone remote named "SomeRcloneRemote". That rclone remote must
   be one configured in your rclone.conf file, which can be located with `rclone
   config file`.

   The `rcloneremotename` is shared with every clone of the repo, so it must be
   the name of a configured remote. [Connection strings](/docs/#connection-strings)
   such as `:local:` or `SomeRcloneRemote,option=value:` are not accepted - put
   the options in the rclone config of each machine instead.

   ```console
   git annex initremote MyRemote         \
       type=external                     \
       externaltype=rclone-builtin       \
       encryption=none                   \
       rcloneremotename=SomeRcloneRemote \
       rcloneprefix=git-annex-content    \
       rclonelayout=nodir
   ```

3. Before you trust this command with your precious data, be sure to **test the
   remote**. This command is very new and has not been tested on many rclone
   backends. Caveat emptor!

   ```console
   git annex testremote MyRemote
   ```

### Importing a tree of files

With git-annex 10.20260717 or newer, the files which are already on an rclone
remote can be [imported][git-annex-import] into a git-annex repo, along with
later changes to them. Rclone never changes the files on the remote.

Set up a git-annex remote with `importtree=yes`. Here `rcloneprefix` is the
directory to import, which defaults to everything on the rclone remote, and
`rclonelayout` isn't used.

```console
git annex initremote MyTree           \
    type=rclone                       \
    importtree=yes                    \
    encryption=none                   \
    rcloneremotename=SomeRcloneRemote \
    rcloneprefix=path/to/directory
git annex import --no-content main --from MyTree
git merge --allow-unrelated-histories MyTree/main
```

With `--no-content` the files aren't downloaded until you `git annex get` them.
This doesn't work if `annex.largefiles` depends on the content of files. Avoid
basing it on their size if that isn't known for some, such as Google documents.

Git-annex doesn't count the remote as a safe copy, since anything can change the
files there. Once a file has been changed or deleted, its old content can't be
fetched, so `git annex get` files soon after importing if you want to keep every
version.

Keys are made from the MD5, SHA-256 or SHA-1 hash which the backend has for each
file. Some backends, such as local and sftp, must read all the files to find
these each time you import.

The import fails if any file or directory can't be read, including a broken
symlink when using `--copy-links`, as otherwise it would be imported as deleted.

Files without a hash, or whose size isn't known, get WORM keys made from their
ID (or name) and modification time. These include Google documents, which are
exported in a different form each time they are read. Git-annex can't verify
these, so `git annex get` [refuses to download them][unverified] unless you
allow it for the remote in each repo that needs to. If one of these files has
changed since it was imported, you will get its new content. Importing without
`--no-content` downloads them straight away, and doesn't need this.

```console
git config remote.MyTree.annex-security-allow-unverified-downloads ACKTHPPT
```

Some backends, such as Google Drive, can have several files with the same name
in a directory. Identical ones are imported once. Otherwise the oldest keeps the
name, and the others have part of their ID added before the extension, for
example `paper_rclone+1A2b3C4d.pdf`.

On Google Drive, a shortcut whose target has been deleted, or can no longer be
accessed, is listed as a file which can't be read, so importing its content or
getting it fails every time. Leave these out by setting
`skip_dangling_shortcuts = true` in the config of the rclone remote.

[git-annex-import]: https://git-annex.branchable.com/git-annex-import/
[unverified]: https://git-annex.branchable.com/git-annex/#index-annex-security-allow-unverified-downloads

Happy annexing!

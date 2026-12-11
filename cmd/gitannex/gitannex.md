Rclone's `gitannex` subcommand enables [git-annex] to store and retrieve content
from an rclone remote. It is meant to be run by git-annex, not directly by
users.

[git-annex]: https://git-annex.branchable.com/

### Concurrent transfers

When git-annex supports the ASYNC protocol extension, it is negotiated
automatically so that one rclone process can handle multiple jobs. Use
git-annex's `-J` option to control parallelism, for example
`git annex copy -J2 --to MyRemote`. No additional rclone configuration is
needed. Without ASYNC negotiation, rclone continues to use the original
protocol.

Once the protocol session starts shutting down, rclone allows a total of
five seconds for cleanup. This is not a time limit on normal transfers.
If cleanup fails or exceeds that budget, rclone exits with a failure status.
Remote operations that have already taken effect are not guaranteed to be
rolled back.

### Installation on Linux

1. Skip this step if your version of git-annex is [10.20240430] or newer.
   Otherwise, you must create a symlink somewhere on your PATH with a particular
   name. This symlink helps git-annex tell rclone it wants to run the "gitannex"
   subcommand.

   Create the helper symlink in "$HOME/bin":

   ```console
   ln -s "$(realpath rclone)" "$HOME/bin/git-annex-remote-rclone-builtin"
   ```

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

Happy annexing!

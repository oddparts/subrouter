# Rename a Claude subscription profile

Use the selected server's account administration command:

```sh
sr account rename claude old@example.test new@example.test
```

The policy and Claude session assignments follow the new name. The profile
keeps its credential directory, creation date, and active-profile selection.
Update any explicit client pins to use the new name.

Restricted tenant keys need the `manage_accounts` capability. Use an available
name in the same pool. Re-authorize a revoked grant before renaming its profile.
If the server reports a serving hold, retry after the provided deadline.

The server saves the rename intent before changing the registry, policy, and
session assignments. If publication is interrupted, the next account load
replays the intent before the pool resumes serving. Use `sr account list`
to check the current name after an interrupted rename.

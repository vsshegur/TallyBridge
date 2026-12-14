# TallyBridge 2.10.1

Maintenance update for Windows and Android.

- Windows: retry empty or unreadable outstanding-party balance exports with a compatibility request, validate closing balances and retain saved figures when neither request can be verified.
- Android: request refreshed receivables/payables and identify live versus saved bill details.
- Regression coverage for both outstanding directions, explicit zero balances and saved-cache protection.

The normal preview workflows build and publish the Windows installer and Android APK. Android is signed with the permanent key when configured; Windows preview does not require production Authenticode signing.

Update the PC first, then Android. Check both companies against the actual Tally outstanding reports before relying on the updated figures. Automatic bill-by-bill background sync is not introduced by this update.

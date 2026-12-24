# Model preferences

This page documents the model preferences of this fork's `main`.
It is for a Coder Agents user who wants some models first in the chat model picker and others out of the way, the same way on every device.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Model preferences exist only with the `fork-model-preferences` experiment.
Start the server with `--experiments=fork-model-preferences` or set `CODER_EXPERIMENTS` to include `fork-model-preferences`.
A fork experiment is not safe for production use and can change or be removed at any time.

## What a preference does

Each model has one of three preferences:

- **Favorite**: the model is listed first in the picker, under **Favorites**.
- **Hidden**: the model is left out of the picker.
- **Default**: the model has no preference and shows in its usual place.

Favoriting a hidden model makes it a favorite, and hiding a favorite makes it hidden.
Pressing an active toggle again restores the default.

A preference changes only what the picker shows.
It doesn't change which models you may use, the organization default, model overrides, or how a chat is routed to a model.
An administrator's model pages keep showing every model.

## Where preferences are stored

The server stores preferences per user and per organization.
They follow you to every browser and device where you sign in, and a preference in one organization doesn't apply in another.
Other users can't see or change your preferences.

## Set a preference in the chat picker

Open the model picker in the chat input.
Each model row has a star button to favorite it and an eye button to hide it.

When at least one model other than the active model is hidden, the picker ends with **Show all (N hidden)**.
N counts those hidden models and leaves out the active model, which the picker always lists.
Select it to list the hidden models too, each marked **Hidden**, so you can restore them.
Select **Hide hidden models** to leave them out again.
**Show all** lists only models that you may use in the organization.

The model that a chat uses stays in the list and stays selected even when you hide it, so you can always tell which model is active.

If your preferences can't be loaded, the picker shows **Couldn't load your model preferences. Retry** instead of the star and eye buttons.
Select it to load them again.
Until they load, the picker lists every model in its usual order.

## Set a preference in settings

Open **Agents**, then **Settings**, then **Model preferences**.
The page lists the models that you may use in the organization, favorites first, with the same star and eye buttons as the picker.
Hidden models are listed too, marked **Hidden**, so you can restore them here.
If you belong to more than one organization, choose the organization at the top of the page.
If the models or your preferences can't be loaded, the page shows the error and a **Retry** button.

## Removed or revoked models

A preference only applies to a model that you can still use in the organization.
When an administrator deletes or disables a model, disables its provider, or removes your access, the model leaves the picker and the settings page.

A disabled model is still readable.
Its preference is kept, and saving a preference for it still succeeds.
When an administrator enables it again, it comes back with the preference it had.

A deleted model, or a model that you can no longer access, isn't readable.
Its preference no longer shows, and saving a preference for it fails with an error.
When your access comes back, the model comes back with the preference it had.

## API

The experiment adds two endpoints.
Both take an organization name or ID and act on the caller's own preferences.

- `GET /api/v2/chats/fork/organizations/{organization}/model-preferences` returns the caller's favorite and hidden models in the organization.
- `PUT /api/v2/chats/fork/organizations/{organization}/model-preferences/{model}` sets the preference of one model.
  The body is like `{"preference": "favorite"}`.
  The value is `favorite`, `hidden` or `default`, and `default` removes the preference.
  The response lists all of the caller's preferences in the organization.

A model that the caller can't read in the organization returns `404`, the same as a model that doesn't exist.
A disabled model that the caller can still read accepts the `PUT`, and `GET` keeps returning its preference.

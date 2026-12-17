package chatprompt

// This file is fork code for the fork-staged-attachments experiment.

// ForkStagedFileNote is the model text of a fork-staged-file part. The file
// may never reach the workspace, so the note names no file, ID or path. A
// later message gives the workspace path once the file is delivered.
const ForkStagedFileNote = "[The user attached a file for the workspace. A later message gives its workspace path if the file is delivered.]"

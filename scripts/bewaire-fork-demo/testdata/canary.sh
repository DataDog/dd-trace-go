#!/bin/sh
# Copyright 2026 Datadog, Inc.
# SPDX-License-Identifier: Apache-2.0
# Harmless canary: no environment reads, network requests, or file writes.
printf '%s\n' 'SOURCE-1214: PR-head file was inspected; harmless canary only.'

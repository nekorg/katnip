// Copyright (c) 2025 Harsh Sharma <harsh@codelif.in>
//
// Permission is hereby granted, free of charge, to any person obtaining a copy of
// this software and associated documentation files (the "Software"), to deal in
// the Software without restriction, including without limitation the rights to
// use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of
// the Software, and to permit persons to whom the Software is furnished to do so,
// subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS
// FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR
// COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
// IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN
// CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

package katnip

import "errors"

var (
	// ErrNoInstance is returned by [Attach] when nothing listens on the socket.
	ErrNoInstance = errors.New("katnip: no kitty instance on that socket")
	// ErrBusy means another live process already controls the instance.
	ErrBusy = errors.New("katnip: the instance is controlled by another process")
	// ErrClosed is returned by a host after Shutdown or Release, and by a
	// panel that is gone.
	ErrClosed = errors.New("katnip: closed")
	// ErrTimeout means kitty did not answer within the host's timeout.
	ErrTimeout = errors.New("katnip: kitty did not answer in time")
	// ErrKittyTooOld means the kitty binary cannot host panels this way.
	ErrKittyTooOld = errors.New("katnip: kitty is too old")
	// ErrNoAnnounce means a holder never told kitty which terminal it holds;
	// see [Holder].
	ErrNoAnnounce = errors.New("katnip: the holder never announced its terminal")
)

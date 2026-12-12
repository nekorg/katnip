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

// Package katnip puts kitty panels on screen and hands back their terminals.
//
// A [Host] is one kitty instance. [Host.Open] makes a panel: kitty runs a
// [Holder] in it, a program that only keeps the terminal open, and katnip
// opens that terminal for this process. Draw on [Panel.TTY] with any
// terminal library. One process drives any number of panels and never runs
// inside one.
//
//	host, err := katnip.Start()
//	if err != nil {
//		return err
//	}
//	defer host.Shutdown()
//
//	bar, err := host.Open(katnip.WithEdge(katnip.EdgeBottom), katnip.WithLines(1))
//	if err != nil {
//		return err
//	}
//	fmt.Fprint(bar.TTY(), "hello")
//	<-bar.Done()
//
// By default kitty dies with this process. To keep panels on screen across a
// crash, start the host [WithLifetime]([Detached]) and [Attach] to it again.
//
// Commands go over kitty's remote control socket. Package rc sends the ones
// katnip has no method for.
package katnip

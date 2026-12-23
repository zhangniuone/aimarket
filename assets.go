// Package aimarket 把网页界面和宣传网站嵌入程序，使发布物只有一个文件。
package aimarket

import "embed"

//go:embed all:frontend/dist website
var Assets embed.FS

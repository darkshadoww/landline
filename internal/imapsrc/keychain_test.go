package imapsrc

import "github.com/delty/landline/internal/osx"

func osxSet(account, secret string) error { return osx.SetSecret(account, secret) }
func osxDel(account string)               { osx.DeleteSecret(account) }
